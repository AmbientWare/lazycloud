package identity

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/database"
	"github.com/AmbientWare/lazycloud/internal/notifications"
	"github.com/AmbientWare/lazycloud/internal/pick"
)

// Sign-in timing. A browser session expires SessionIdle after its last
// use, renewed at most once per sessionRenewal, and SessionMaxAge after
// sign-in at the latest; a sign-in started but not finished is abandoned
// after SignInTTL.
const (
	SessionIdle    = 7 * 24 * time.Hour
	SessionMaxAge  = 30 * 24 * time.Hour
	sessionRenewal = 24 * time.Hour
	SignInTTL      = 10 * time.Minute
	// SignInCallbackPath is where WorkOS returns the browser, under the
	// public URL.
	SignInCallbackPath = "/auth/callback"
	sessionPrefix      = "lcs_"
)

// WorkOSConfig is the WorkOS environment people sign in through. Its hosted
// page offers every method the environment enables, an organization's
// single sign-on included. APIURL defaults to api.workos.com.
type WorkOSConfig struct {
	ClientID string
	APIKey   string
	APIURL   string
}

// Sign-in failures the browser is told about by name.
var (
	ErrSignInUnavailable = errors.New("sign-in is not configured")
	// ErrSignInState means the sign-in expired, was replayed or did not
	// start in this browser.
	ErrSignInState = errors.New("sign-in state is invalid")
	// ErrReturnPath means return_to is not a same-origin path.
	ErrReturnPath = errors.New("return path must be a path beginning with a single /")
	// ErrAccountDisabled means the account exists and is disabled.
	ErrAccountDisabled = errors.New("account is disabled")
)

// WorkOSError is a failed call to WorkOS. Refused means WorkOS rejected
// this sign-in and the same attempt will be rejected again; otherwise
// WorkOS failed or rejected our credentials, and a later attempt may
// succeed.
type WorkOSError struct {
	Refused bool
	Message string
}

func (e *WorkOSError) Error() string { return "workos: " + e.Message }

type workOS struct {
	cfg          WorkOSConfig
	redirectURI  string
	signedOutURL string
	client       *http.Client
}

func newWorkOS(cfg WorkOSConfig, publicURL string) *workOS {
	cfg.APIURL = strings.TrimRight(cmp.Or(cfg.APIURL, "https://api.workos.com"), "/")
	return &workOS{
		cfg: cfg, redirectURI: publicURL + SignInCallbackPath, signedOutURL: publicURL + "/",
		client: &http.Client{Timeout: 10 * time.Second},
	}
}

func (w *workOS) configured() bool { return w.cfg.ClientID != "" && w.cfg.APIKey != "" }

// SignInStart is where to send the browser and the cookie to set first.
type SignInStart struct {
	AuthorizeURL string
	// Cookie holds the state, PKCE verifier and return path; it is set
	// HttpOnly for SignInTTL and read back by CompleteSignIn.
	Cookie string
}

// BeginSignIn starts a sign-in that returns to returnTo, a path on this
// origin. The state travels through WorkOS and back; the verifier and
// return path stay in the browser's cookie, so nothing is stored until the
// sign-in completes.
func (i *Identity) BeginSignIn(returnTo string) (SignInStart, error) {
	if !i.workos.configured() {
		return SignInStart{}, ErrSignInUnavailable
	}
	if err := CheckReturnPath(returnTo); err != nil {
		return SignInStart{}, err
	}
	state, err := RandomSecret(secretBytes)
	if err != nil {
		return SignInStart{}, err
	}
	verifier, err := RandomSecret(secretBytes)
	if err != nil {
		return SignInStart{}, err
	}
	challenge := sha256.Sum256([]byte(verifier))
	query := url.Values{
		"response_type":         {"code"},
		"client_id":             {i.workos.cfg.ClientID},
		"redirect_uri":          {i.workos.redirectURI},
		"provider":              {"authkit"},
		"state":                 {state},
		"code_challenge":        {base64.RawURLEncoding.EncodeToString(challenge[:])},
		"code_challenge_method": {"S256"},
	}
	return SignInStart{
		AuthorizeURL: i.workos.cfg.APIURL + "/user_management/authorize?" + query.Encode(),
		Cookie:       state + "." + verifier + "." + base64.RawURLEncoding.EncodeToString([]byte(returnTo)),
	}, nil
}

// CheckReturnPath accepts only a path on this origin: anything that could
// name a host would make sign-in an open redirect.
func CheckReturnPath(path string) error {
	if path == "" {
		return nil
	}
	if len(path) > 512 || !strings.HasPrefix(path, "/") || strings.HasPrefix(path, "//") ||
		strings.ContainsAny(path, "\\ \t\r\n\x00") {
		return ErrReturnPath
	}
	for _, r := range path {
		if r < 0x20 || r == 0x7f {
			return ErrReturnPath
		}
	}
	parsed, err := url.Parse(path)
	if err != nil || parsed.Host != "" || parsed.Scheme != "" {
		return ErrReturnPath
	}
	for segment := range strings.SplitSeq(parsed.Path, "/") {
		if segment == ".." {
			return ErrReturnPath
		}
	}
	return nil
}

// Session is a new browser session. Token goes into the session cookie and
// is never readable again.
type Session struct {
	Token           string
	CookieExpiresAt time.Time
	// ReturnTo is where the browser asked to land, or empty.
	ReturnTo string
}

// CompleteSignIn finishes a sign-in: it checks state against the cookie
// BeginSignIn set, redeems code with WorkOS, finds or creates the account
// and its owned workspace, and opens a session.
func (i *Identity) CompleteSignIn(ctx context.Context, cookie, state, code string) (Session, error) {
	if !i.workos.configured() {
		return Session{}, ErrSignInUnavailable
	}
	parts := strings.Split(cookie, ".")
	if len(parts) != 3 || state == "" || code == "" ||
		subtle.ConstantTimeCompare([]byte(parts[0]), []byte(state)) != 1 {
		return Session{}, ErrSignInState
	}
	returnTo, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil || CheckReturnPath(string(returnTo)) != nil {
		return Session{}, ErrSignInState
	}
	profile, err := i.workos.identify(ctx, code, parts[1])
	if err != nil {
		return Session{}, err
	}
	var session Session
	err = pgx.BeginFunc(ctx, i.pool, func(tx pgx.Tx) error {
		q := i.queries.WithTx(tx)
		user, created, err := resolveAccount(ctx, q, profile)
		if err != nil {
			return err
		}
		if created {
			if err := notifications.EnqueueAdminAlert(ctx, tx, signUpAlert(profile)); err != nil {
				return err
			}
		}
		if _, err := q.OwnedWorkspace(ctx, uuid.UUID(user)); errors.Is(err, pgx.ErrNoRows) {
			name, err := availableWorkspaceName(ctx, q, profile.claimedMailbox(), user)
			if err != nil {
				return err
			}
			if _, err := addWorkspace(ctx, tx, name, user); err != nil {
				return err
			}
		} else if err != nil {
			return fmt.Errorf("read owned workspace: %w", err)
		}
		session, err = openSession(ctx, q, user, &profile.WorkOSSessionID)
		return err
	})
	if err != nil {
		return Session{}, fmt.Errorf("complete sign-in: %w", err)
	}
	session.ReturnTo = string(returnTo)
	return session, nil
}

func resolveAccount(ctx context.Context, q *Queries, profile signInProfile) (UserID, bool, error) {
	if err := q.LockSignInSubject(ctx, profile.WorkOSUserID); err != nil {
		return UserID{}, false, fmt.Errorf("lock sign-in subject: %w", err)
	}
	email := profile.VerifiedEmail
	update := func(id uuid.UUID, status string) (UserID, error) {
		if UserStatus(status) != UserActive {
			return UserID{}, ErrAccountDisabled
		}
		if err := q.UpdateSignInProfile(ctx, UpdateSignInProfileParams{
			DisplayName: profile.DisplayName, AvatarUrl: profile.AvatarURL, WorkosUserID: profile.WorkOSUserID,
			Email: email, ID: id,
		}); err != nil {
			return UserID{}, fmt.Errorf("update account profile: %w", err)
		}
		return UserID(id), nil
	}
	existing, err := q.UserByWorkOSID(ctx, profile.WorkOSUserID)
	if err == nil {
		id, err := update(existing.ID, existing.Status)
		return id, false, err
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return UserID{}, false, fmt.Errorf("read account: %w", err)
	}
	if email != nil {
		unlinked, err := q.UnlinkedUserByEmail(ctx, *email)
		if err == nil {
			id, err := update(unlinked.ID, unlinked.Status)
			return id, false, err
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return UserID{}, false, fmt.Errorf("read account by email: %w", err)
		}
	}
	id, err := q.InsertSignedInUser(ctx, InsertSignedInUserParams{
		Email: email, DisplayName: profile.DisplayName, AvatarUrl: profile.AvatarURL, WorkosUserID: profile.WorkOSUserID,
	})
	if err != nil {
		return UserID{}, false, fmt.Errorf("insert account: %w", err)
	}
	return UserID(id), true, nil
}

func signUpAlert(p signInProfile) notifications.Alert {
	var facts []notifications.Fact
	if p.DisplayName != nil {
		facts = append(facts, notifications.Fact{Label: "Name", Value: *p.DisplayName})
	}
	return notifications.Alert{
		Subject: "New sign-up: " + p.ClaimedAddress,
		Facts:   append(facts, notifications.Fact{Label: "Email", Value: pick.Or(p.VerifiedEmail, "None verified")}),
	}
}

func availableWorkspaceName(ctx context.Context, q *Queries, mailbox string, user UserID) (string, error) {
	base := workspaceNameFrom(mailbox)
	var candidates []string
	if base != "" {
		candidates = append(candidates, base)
		for n := 2; n <= 9; n++ {
			candidates = append(candidates, fmt.Sprintf("%s-%d", strings.TrimRight(base[:min(len(base), 60)], "-"), n))
		}
	}
	taken, err := q.TakenWorkspaceNames(ctx, candidates)
	if err != nil {
		return "", fmt.Errorf("read taken workspace names: %w", err)
	}
	used := map[string]bool{}
	for _, name := range taken {
		used[name] = true
	}
	for _, name := range candidates {
		if !used[name] {
			return name, nil
		}
	}
	return "workspace-" + user.String(), nil
}

func workspaceNameFrom(mailbox string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(mailbox) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		} else {
			b.WriteRune('-')
		}
	}
	name := strings.Trim(b.String(), "-")
	if name == "" {
		return ""
	}
	if name[0] < 'a' || name[0] > 'z' {
		name = "w-" + name
	}
	return strings.TrimRight(name[:min(len(name), 63)], "-")
}

func openSession(ctx context.Context, q *Queries, user UserID, workOSSessionToEnd *string) (Session, error) {
	token, digest, err := newSecret(sessionPrefix)
	if err != nil {
		return Session{}, err
	}
	now := time.Now()
	if _, err := q.InsertSession(ctx, InsertSessionParams{
		UserID: uuid.UUID(user), TokenHash: digest, ExpiresAt: now.Add(SessionIdle), WorkosSessionID: workOSSessionToEnd,
	}); err != nil {
		return Session{}, fmt.Errorf("insert session: %w", err)
	}
	return Session{Token: token, CookieExpiresAt: now.Add(SessionMaxAge)}, nil
}

// AuthenticateSession resolves a session cookie to its principal and
// renews the session.
func (i *Identity) AuthenticateSession(ctx context.Context, token string) (Principal, error) {
	row, err := i.queries.AuthenticateSession(ctx, AuthenticateSessionParams{
		TokenHash: HashToken(token), IdleSeconds: SessionIdle.Seconds(), MaxAgeSeconds: SessionMaxAge.Seconds(),
		RenewWithinSeconds: (SessionIdle - sessionRenewal).Seconds(),
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return Principal{}, ErrUnauthenticated
	}
	if err != nil {
		return Principal{}, fmt.Errorf("authenticate session: %w", err)
	}
	id := SessionID(row.ID)
	return Principal{User: UserID(row.UserID), Email: pick.Value(row.Email), IsAdmin: row.IsAdmin, Session: &id}, nil
}

// SignOut ends the browser session that made the request and no other. It
// returns where the browser goes next to end the WorkOS session the sign-in
// began, or nil when the session has none. WorkOS keeps that session in the
// browser, so until it ends there the hosted page signs the same person
// back in without asking who they are.
func (i *Identity) SignOut(ctx context.Context, p Principal) (*string, error) {
	if p.Session == nil {
		return nil, &apitypes.Error{Code: apitypes.Conflict, Message: "only a browser session signs out; revoke a token instead"}
	}
	var workOSSession *string
	err := pgx.BeginFunc(ctx, i.pool, func(tx pgx.Tx) error {
		var err error
		if workOSSession, err = i.queries.WithTx(tx).DeleteSession(ctx, uuid.UUID(*p.Session)); err != nil {
			return err
		}
		return database.Notify(ctx, tx, ChannelAccess, p.User.String())
	})
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && workOSSession == nil) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("delete session: %w", err)
	}
	return new(i.workos.signOutURL(*workOSSession)), nil
}

// User is an account's profile.
type User struct {
	ID          UserID
	Email       string
	DisplayName string
	AvatarURL   string
	IsAdmin     bool
	Status      UserStatus
	CreatedAt   time.Time
}

// Me returns the caller's profile.
func (i *Identity) Me(ctx context.Context, p Principal) (User, error) {
	row, err := i.queries.UserProfile(ctx, uuid.UUID(p.User))
	if errors.Is(err, pgx.ErrNoRows) {
		return User{}, ErrUnauthenticated
	}
	if err != nil {
		return User{}, fmt.Errorf("read profile: %w", err)
	}
	return userFrom(row), nil
}

type SignInProvider string

const (
	SignInApple     SignInProvider = "apple"
	SignInGitHub    SignInProvider = "github"
	SignInGoogle    SignInProvider = "google"
	SignInMicrosoft SignInProvider = "microsoft"
	// SignInOther is a provider WorkOS names and this package does not.
	SignInOther SignInProvider = "other"
)

// SignInProviders asks WorkOS which outside accounts are linked to the
// caller's account, each listed once. An account that has not signed in
// through WorkOS has none.
func (i *Identity) SignInProviders(ctx context.Context, p Principal) ([]SignInProvider, error) {
	workosUser, err := i.queries.WorkOSUserID(ctx, uuid.UUID(p.User))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrUnauthenticated
	}
	if err != nil {
		return nil, fmt.Errorf("read workos user: %w", err)
	}
	if workosUser == nil {
		return nil, nil
	}
	if !i.workos.configured() {
		return nil, ErrSignInUnavailable
	}
	return i.workos.linkedProviders(ctx, *workosUser)
}

func (w *workOS) linkedProviders(ctx context.Context, user string) ([]SignInProvider, error) {
	path := "/user_management/users/" + url.PathEscape(user) + "/identities"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, w.cfg.APIURL+path, nil)
	if err != nil {
		return nil, fmt.Errorf("build workos identities request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+w.cfg.APIKey)
	status, data, err := w.send(req)
	if err != nil {
		return nil, err
	}
	if status >= 300 {
		return nil, &WorkOSError{Message: path + " answered " + strconv.Itoa(status)}
	}
	var identities []struct {
		Provider string `json:"provider"`
	}
	if err := json.Unmarshal(data, &identities); err != nil {
		return nil, &WorkOSError{Message: path + " answered unreadable JSON"}
	}
	providers := make([]SignInProvider, len(identities))
	for n, linked := range identities {
		switch linked.Provider {
		case "AppleOAuth":
			providers[n] = SignInApple
		case "GitHubOAuth":
			providers[n] = SignInGitHub
		case "GoogleOAuth":
			providers[n] = SignInGoogle
		case "MicrosoftOAuth":
			providers[n] = SignInMicrosoft
		default:
			providers[n] = SignInOther
		}
	}
	slices.Sort(providers)
	return slices.Compact(providers), nil
}

func (w *workOS) send(req *http.Request) (status int, body []byte, err error) {
	resp, err := w.client.Do(req)
	if err != nil {
		return 0, nil, &WorkOSError{Message: "request failed: " + err.Error()}
	}
	defer func() { _ = resp.Body.Close() }()
	body, err = io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return 0, nil, &WorkOSError{Message: "read answer: " + err.Error()}
	}
	return resp.StatusCode, body, nil
}

type signInProfile struct {
	WorkOSUserID    string
	WorkOSSessionID string
	VerifiedEmail   *string
	ClaimedAddress  string
	DisplayName     *string
	AvatarURL       *string
}

func (p signInProfile) claimedMailbox() string {
	mailbox, _, _ := strings.Cut(p.ClaimedAddress, "@")
	return mailbox
}

func (w *workOS) identify(ctx context.Context, code, verifier string) (signInProfile, error) {
	body, err := json.Marshal(map[string]string{
		"client_id": w.cfg.ClientID, "client_secret": w.cfg.APIKey, "grant_type": "authorization_code",
		"code": code, "code_verifier": verifier,
	})
	if err != nil {
		return signInProfile{}, fmt.Errorf("encode workos authentication: %w", err)
	}
	const path = "/user_management/authenticate"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, w.cfg.APIURL+path, bytes.NewReader(body))
	if err != nil {
		return signInProfile{}, fmt.Errorf("build workos authentication: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	status, data, err := w.send(req)
	if err != nil {
		return signInProfile{}, err
	}
	if status >= 300 {
		// WorkOS names an OAuth failure in error and others in code.
		var failure struct {
			Error string `json:"error"`
			Code  string `json:"code"`
		}
		reason := "with an unreadable body"
		if json.Unmarshal(data, &failure) == nil {
			reason = cmp.Or(failure.Error, failure.Code)
		}
		ourCredentialsRejected := reason == "invalid_client" || status == http.StatusUnauthorized
		retryLater := status == http.StatusTooManyRequests || status == http.StatusRequestTimeout
		return signInProfile{}, &WorkOSError{
			Refused: status >= 400 && status < 500 && !ourCredentialsRejected && !retryLater,
			Message: strings.TrimSpace(path + " answered " + strconv.Itoa(status) + " " + reason),
		}
	}
	var answer struct {
		User struct {
			ID                string  `json:"id"`
			Email             string  `json:"email"`
			EmailVerified     bool    `json:"email_verified"`
			FirstName         *string `json:"first_name"`
			LastName          *string `json:"last_name"`
			ProfilePictureURL *string `json:"profile_picture_url"`
		} `json:"user"`
		AccessToken string `json:"access_token"`
	}
	if err := json.Unmarshal(data, &answer); err != nil {
		return signInProfile{}, &WorkOSError{Message: path + " answered unreadable JSON"}
	}
	if answer.User.ID == "" {
		return signInProfile{}, &WorkOSError{Message: "user has no id"}
	}
	session, err := unverifiedSessionClaim(answer.AccessToken)
	if err != nil {
		return signInProfile{}, err
	}
	name := strings.TrimSpace(pick.Value(answer.User.FirstName) + " " + pick.Value(answer.User.LastName))
	profile := signInProfile{
		WorkOSUserID: answer.User.ID, WorkOSSessionID: session, ClaimedAddress: answer.User.Email,
		DisplayName: pick.NilIfZero(name), AvatarURL: pick.NilIfZero(pick.Value(answer.User.ProfilePictureURL)),
	}
	if answer.User.EmailVerified && answer.User.Email != "" {
		profile.VerifiedEmail = &answer.User.Email
	}
	return profile, nil
}

func unverifiedSessionClaim(accessToken string) (string, error) {
	parts := strings.Split(accessToken, ".")
	if len(parts) != 3 {
		return "", &WorkOSError{Message: "access token is not a JWT"}
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return "", &WorkOSError{Message: "access token payload is not base64url"}
	}
	var claims struct {
		SessionID string `json:"sid"`
	}
	if err := json.Unmarshal(payload, &claims); err != nil || claims.SessionID == "" {
		return "", &WorkOSError{Message: "access token names no session"}
	}
	return claims.SessionID, nil
}

func (w *workOS) signOutURL(session string) string {
	query := url.Values{"session_id": {session}, "return_to": {w.signedOutURL}}
	return w.cfg.APIURL + "/user_management/sessions/logout?" + query.Encode()
}
