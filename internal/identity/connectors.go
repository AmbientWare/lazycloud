package identity

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/database"
)

const (
	ConnectorTokenLifetime = time.Hour
	connectorCodeTTL       = time.Minute
	// ConnectorIdleLimit is how long a host may go without refreshing
	// before housekeeping ends its connector.
	ConnectorIdleLimit = 90 * 24 * time.Hour

	clientPrefix           = "lcc_"
	connectorCodePrefix    = "lco_"
	refreshPrefix          = "lcr_"
	defaultClientName      = "MCP client"
	clientInstanceBytes    = 12
	maxClientRedirectURIs  = 10
	maxRedirectURILength   = 512
	maxClientIDLength      = 768
	maxConnectorWorkspaces = 50
	maxConnectorStateSize  = 1024
)

// ConnectErrorCode is an OAuth error code, which hosts act on.
type ConnectErrorCode string

const (
	ConnectInvalidRequest        ConnectErrorCode = "invalid_request"
	ConnectInvalidClient         ConnectErrorCode = "invalid_client"
	ConnectInvalidGrant          ConnectErrorCode = "invalid_grant"
	ConnectInvalidRedirectURI    ConnectErrorCode = "invalid_redirect_uri"
	ConnectInvalidClientMetadata ConnectErrorCode = "invalid_client_metadata"
	ConnectUnsupportedGrantType  ConnectErrorCode = "unsupported_grant_type"
)

type ConnectError struct {
	Code        ConnectErrorCode
	Description string
}

func (e *ConnectError) Error() string { return e.Description }

func refuseConnect(code ConnectErrorCode, format string, args ...any) error {
	return &ConnectError{Code: code, Description: fmt.Sprintf(format, args...)}
}

// ErrConnectorsUnavailable means the server has no key to sign client ids.
var ErrConnectorsUnavailable = errors.New("connectors are not configured")

var errRefreshRefused = errors.New("the refresh token is not current")

// ConnectorClient is a registered host. Its client id carries this record
// and the server's signature over it, so registering stores nothing.
type ConnectorClient struct {
	Name         string   `json:"n"`
	RedirectURIs []string `json:"r"`
	// Instance tells apart hosts that registered the same name and URIs.
	Instance string `json:"i"`
}

// RegisterConnectorClient returns a client id for a host that will send
// people back to one of redirectURIs.
func (i *Identity) RegisterConnectorClient(name string, redirectURIs []string) (string, ConnectorClient, error) {
	if len(i.cfg.ConnectorKey) == 0 {
		return "", ConnectorClient{}, ErrConnectorsUnavailable
	}
	name = clientName(name, defaultClientName)
	if len(redirectURIs) == 0 || len(redirectURIs) > maxClientRedirectURIs {
		return "", ConnectorClient{}, refuseConnect(ConnectInvalidRedirectURI, "register 1 to %d redirect URIs", maxClientRedirectURIs)
	}
	for _, uri := range redirectURIs {
		if err := checkRedirectURI(uri); err != nil {
			return "", ConnectorClient{}, err
		}
	}
	instance, err := RandomSecret(clientInstanceBytes)
	if err != nil {
		return "", ConnectorClient{}, err
	}
	client := ConnectorClient{Name: name, RedirectURIs: redirectURIs, Instance: instance}
	record, err := json.Marshal(client)
	if err != nil {
		return "", ConnectorClient{}, fmt.Errorf("encode client: %w", err)
	}
	encode := base64.RawURLEncoding.EncodeToString
	id := clientPrefix + encode(record) + "." + encode(i.signClient(record))
	if len(id) > maxClientIDLength {
		return "", ConnectorClient{}, refuseConnect(ConnectInvalidClientMetadata, "register fewer or shorter redirect URIs")
	}
	return id, client, nil
}

func (i *Identity) signClient(record []byte) []byte {
	mac := hmac.New(sha256.New, i.cfg.ConnectorKey)
	mac.Write(record)
	return mac.Sum(nil)
}

func (i *Identity) connectorClient(clientID string) (ConnectorClient, error) {
	unknown := refuseConnect(ConnectInvalidClient, "unknown client; register again")
	if len(i.cfg.ConnectorKey) == 0 {
		return ConnectorClient{}, ErrConnectorsUnavailable
	}
	body, ok := strings.CutPrefix(clientID, clientPrefix)
	if !ok {
		return ConnectorClient{}, unknown
	}
	encodedRecord, encodedSignature, ok := strings.Cut(body, ".")
	if !ok {
		return ConnectorClient{}, unknown
	}
	record, err := base64.RawURLEncoding.DecodeString(encodedRecord)
	if err != nil {
		return ConnectorClient{}, unknown
	}
	signature, err := base64.RawURLEncoding.DecodeString(encodedSignature)
	if err != nil || !hmac.Equal(signature, i.signClient(record)) {
		return ConnectorClient{}, unknown
	}
	var client ConnectorClient
	if err := json.Unmarshal(record, &client); err != nil {
		return ConnectorClient{}, unknown
	}
	return client, nil
}

func checkRedirectURI(raw string) error {
	u, err := url.Parse(raw)
	switch {
	case err != nil, len(raw) > maxRedirectURILength, u.Host == "", u.User != nil, u.Fragment != "":
	case u.Scheme == "https", u.Scheme == "http" && loopback(u.Hostname()):
		return nil
	}
	return refuseConnect(ConnectInvalidRedirectURI, "redirect URI %q must be https, or http on localhost, with no fragment", raw)
}

func loopback(host string) bool {
	ip := net.ParseIP(host)
	return host == "localhost" || ip != nil && ip.IsLoopback()
}

// allowsRedirect matches exactly, except that a loopback redirect may use
// any port: such a host picks a free one at sign-in (RFC 8252 section 7.3).
func (c ConnectorClient) allowsRedirect(redirect string) bool {
	u, err := url.Parse(redirect)
	if err != nil || checkRedirectURI(redirect) != nil {
		return false
	}
	for _, registered := range c.RedirectURIs {
		if registered == redirect {
			return true
		}
		r, err := url.Parse(registered)
		if err == nil && loopback(r.Hostname()) && r.Scheme == u.Scheme && r.Hostname() == u.Hostname() &&
			r.EscapedPath() == u.EscapedPath() && r.RawQuery == u.RawQuery {
			return true
		}
	}
	return false
}

// ConnectorRequest is what a host sends a person to the approval page
// with.
type ConnectorRequest struct {
	ClientID            string
	RedirectURI         string
	CodeChallenge       string
	CodeChallengeMethod string
	State               string
}

var codeChallengePattern = regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)

func (i *Identity) checkConnectorRequest(req ConnectorRequest) (ConnectorClient, error) {
	client, err := i.connectorClient(req.ClientID)
	if err != nil {
		return ConnectorClient{}, err
	}
	if !client.allowsRedirect(req.RedirectURI) {
		return ConnectorClient{}, refuseConnect(ConnectInvalidRequest, "the client did not register redirect URI %q", req.RedirectURI)
	}
	if req.CodeChallengeMethod != "S256" || !codeChallengePattern.MatchString(req.CodeChallenge) {
		return ConnectorClient{}, refuseConnect(ConnectInvalidRequest, "an S256 code challenge is required")
	}
	if len(req.State) > maxConnectorStateSize {
		return ConnectorClient{}, refuseConnect(ConnectInvalidRequest, "state is too long")
	}
	return client, nil
}

// ConnectorPreview is what the approval page shows before the person
// decides: the name the host gave itself and where they will be sent.
type ConnectorPreview struct {
	ClientName   string
	RedirectHost string
}

// PreviewConnector checks a request for the person about to decide it.
func (i *Identity) PreviewConnector(p Principal, req ConnectorRequest) (ConnectorPreview, error) {
	if err := p.RequireAccount("connect an app"); err != nil {
		return ConnectorPreview{}, err
	}
	client, err := i.checkConnectorRequest(req)
	if err != nil {
		return ConnectorPreview{}, err
	}
	redirect, err := url.Parse(req.RedirectURI)
	if err != nil {
		return ConnectorPreview{}, fmt.Errorf("parse redirect URI: %w", err)
	}
	return ConnectorPreview{ClientName: client.Name, RedirectHost: redirect.Host}, nil
}

// ApproveConnector lets the host act in workspaces for the caller and
// returns where to send the browser: the host's redirect URI carrying a
// code. A token restricted to chosen workspaces cannot approve.
func (i *Identity) ApproveConnector(ctx context.Context, p Principal, req ConnectorRequest, workspaces []string) (string, error) {
	if err := p.RequireAccount("connect an app"); err != nil {
		return "", err
	}
	client, err := i.checkConnectorRequest(req)
	if err != nil {
		return "", err
	}
	if len(workspaces) == 0 || len(workspaces) > maxConnectorWorkspaces {
		return "", apitypes.Invalid("choose 1 to %d workspaces", maxConnectorWorkspaces)
	}
	ids := make([]uuid.UUID, 0, len(workspaces))
	for _, name := range workspaces {
		ws, err := i.AuthorizeWorkspace(ctx, p, name)
		if err != nil {
			return "", err
		}
		if !slices.Contains(ids, uuid.UUID(ws.ID)) {
			ids = append(ids, uuid.UUID(ws.ID))
		}
	}
	code, digest, err := newSecret(connectorCodePrefix)
	if err != nil {
		return "", err
	}
	if err := i.queries.InsertConnectorCode(ctx, InsertConnectorCodeParams{
		CodeHash: digest, UserID: uuid.UUID(p.User), WorkspaceIds: ids, ClientName: client.Name,
		ClientHash: HashToken(req.ClientID), RedirectUri: req.RedirectURI, CodeChallenge: req.CodeChallenge,
		ExpiresAt: time.Now().Add(connectorCodeTTL),
	}); err != nil {
		return "", fmt.Errorf("insert connector code: %w", err)
	}
	redirect, err := url.Parse(req.RedirectURI)
	if err != nil {
		return "", fmt.Errorf("parse redirect URI: %w", err)
	}
	query := redirect.Query()
	query.Set("code", code)
	query.Set("iss", i.cfg.PublicURL)
	if req.State != "" {
		query.Set("state", req.State)
	}
	redirect.RawQuery = query.Encode()
	return redirect.String(), nil
}

// ConnectorTokens is what a host receives for a code or a refresh token.
type ConnectorTokens struct {
	AccessToken  string
	RefreshToken string
	ExpiresIn    time.Duration
}

// ExchangeConnectorCode opens the connector a person approved. The code
// works once, for the client and redirect URI it was issued to, and only
// with the verifier behind its challenge.
func (i *Identity) ExchangeConnectorCode(ctx context.Context, clientID, code, redirectURI, verifier string) (ConnectorTokens, error) {
	if _, err := i.connectorClient(clientID); err != nil {
		return ConnectorTokens{}, err
	}
	row, err := i.queries.TakeConnectorCode(ctx, HashToken(code))
	if errors.Is(err, pgx.ErrNoRows) {
		return ConnectorTokens{}, refuseConnect(ConnectInvalidGrant, "the code is unknown or was already used")
	}
	if err != nil {
		return ConnectorTokens{}, fmt.Errorf("take connector code: %w", err)
	}
	challenge := sha256.Sum256([]byte(verifier))
	switch {
	case !row.Live:
		return ConnectorTokens{}, refuseConnect(ConnectInvalidGrant, "the code has expired")
	case !hmac.Equal(row.ClientHash, HashToken(clientID)), row.RedirectUri != redirectURI:
		return ConnectorTokens{}, refuseConnect(ConnectInvalidGrant, "the code was issued to another client or redirect URI")
	case subtle.ConstantTimeCompare([]byte(base64.RawURLEncoding.EncodeToString(challenge[:])), []byte(row.CodeChallenge)) != 1:
		return ConnectorTokens{}, refuseConnect(ConnectInvalidGrant, "the code verifier does not match")
	}
	var tokens ConnectorTokens
	err = pgx.BeginFunc(ctx, i.pool, func(tx pgx.Tx) error {
		q := i.queries.WithTx(tx)
		refresh, refreshHash, err := newSecret(refreshPrefix)
		if err != nil {
			return err
		}
		id, err := q.InsertConnector(ctx, InsertConnectorParams{
			UserID: row.UserID, ClientName: row.ClientName, ClientHash: row.ClientHash, RefreshHash: refreshHash,
		})
		if err != nil {
			return fmt.Errorf("insert connector: %w", err)
		}
		if err := q.InsertConnectorWorkspaces(ctx, InsertConnectorWorkspacesParams{ConnectorID: id, WorkspaceIds: row.WorkspaceIds}); err != nil {
			return fmt.Errorf("insert connector workspaces: %w", err)
		}
		access, err := mintConnectorToken(ctx, q, id, row.UserID, row.ClientName)
		tokens = ConnectorTokens{AccessToken: access, RefreshToken: refresh, ExpiresIn: ConnectorTokenLifetime}
		return err
	})
	if err != nil {
		return ConnectorTokens{}, fmt.Errorf("exchange connector code: %w", err)
	}
	return tokens, nil
}

// RefreshConnector replaces a connector's tokens. The refresh token
// presented stops working, so one that leaks is good for a single use.
func (i *Identity) RefreshConnector(ctx context.Context, clientID, refreshToken string) (ConnectorTokens, error) {
	if _, err := i.connectorClient(clientID); err != nil {
		return ConnectorTokens{}, err
	}
	var tokens ConnectorTokens
	err := pgx.BeginFunc(ctx, i.pool, func(tx pgx.Tx) error {
		q := i.queries.WithTx(tx)
		refresh, refreshHash, err := newSecret(refreshPrefix)
		if err != nil {
			return err
		}
		row, err := q.RotateConnector(ctx, RotateConnectorParams{
			NextHash: refreshHash, RefreshHash: HashToken(refreshToken), ClientHash: HashToken(clientID),
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return errRefreshRefused
		}
		if err != nil {
			return fmt.Errorf("rotate connector: %w", err)
		}
		if err := q.RetireConnectorToken(ctx, RetireConnectorTokenParams{RefreshHash: HashToken(refreshToken), ConnectorID: row.ID}); err != nil {
			return fmt.Errorf("retire refresh token: %w", err)
		}
		if err := q.DeleteConnectorTokens(ctx, &row.ID); err != nil {
			return fmt.Errorf("delete connector tokens: %w", err)
		}
		access, err := mintConnectorToken(ctx, q, row.ID, row.UserID, row.ClientName)
		tokens = ConnectorTokens{AccessToken: access, RefreshToken: refresh, ExpiresIn: ConnectorTokenLifetime}
		return err
	})
	if errors.Is(err, errRefreshRefused) {
		if _, err := i.queries.DeleteReplayedConnector(ctx, DeleteReplayedConnectorParams{
			RefreshHash: HashToken(refreshToken), ClientHash: HashToken(clientID),
		}); err != nil {
			return ConnectorTokens{}, fmt.Errorf("end replayed connector: %w", err)
		}
		return ConnectorTokens{}, refuseConnect(ConnectInvalidGrant, "the refresh token is unknown, was already used or its connector was removed")
	}
	if err != nil {
		return ConnectorTokens{}, fmt.Errorf("refresh connector: %w", err)
	}
	return tokens, nil
}

func mintConnectorToken(ctx context.Context, q *Queries, connector, user uuid.UUID, name string) (string, error) {
	secret, digest, err := NewToken()
	if err != nil {
		return "", err
	}
	if _, err := q.InsertToken(ctx, InsertTokenParams{
		UserID: user, ConnectorID: &connector, Name: name, TokenHash: digest,
		Prefix: DisplayPrefix(secret), ExpiresAt: new(time.Now().Add(ConnectorTokenLifetime)),
	}); err != nil {
		return "", fmt.Errorf("insert connector token: %w", err)
	}
	return secret, nil
}

type ConnectorID uuid.UUID

// Connector is a host a person connected, as that person sees it.
type Connector struct {
	ID         ConnectorID
	ClientName string
	Workspaces []string
	CreatedAt  time.Time
	// RefreshedAt is when the host last renewed its access, which it does
	// about hourly while in use.
	RefreshedAt time.Time
}

// ConnectorPage is one page of connectors, newest first.
type ConnectorPage struct {
	Connectors []Connector
	Next       *ConnectorID
}

func (i *Identity) ListConnectors(ctx context.Context, p Principal, before *ConnectorID, limit int) (ConnectorPage, error) {
	if err := p.RequireAccount("list connectors"); err != nil {
		return ConnectorPage{}, err
	}
	size := database.PageSize[int32](limit)
	rows, err := i.queries.ListConnectors(ctx, ListConnectorsParams{
		UserID: uuid.UUID(p.User), Before: (*uuid.UUID)(before), RowLimit: size + 1,
	})
	if err != nil {
		return ConnectorPage{}, fmt.Errorf("list connectors: %w", err)
	}
	var page ConnectorPage
	rows, more := database.Page(rows, size)
	if more {
		page.Next = new(ConnectorID(rows[len(rows)-1].ID))
	}
	for _, row := range rows {
		page.Connectors = append(page.Connectors, Connector{
			ID: ConnectorID(row.ID), ClientName: row.ClientName,
			Workspaces: row.WorkspaceNames, CreatedAt: row.CreatedAt, RefreshedAt: row.RefreshedAt,
		})
	}
	return page, nil
}

// RemoveConnector ends one of the caller's connectors and its tokens.
func (i *Identity) RemoveConnector(ctx context.Context, p Principal, id ConnectorID) error {
	if err := p.RequireAccount("remove connectors"); err != nil {
		return err
	}
	removed, err := i.queries.DeleteConnector(ctx, DeleteConnectorParams{ID: uuid.UUID(id), UserID: uuid.UUID(p.User)})
	if err != nil {
		return fmt.Errorf("delete connector: %w", err)
	}
	if removed == 0 {
		return ErrNotFound
	}
	return nil
}
