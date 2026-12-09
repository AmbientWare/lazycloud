package storage

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/smithy-go"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/awsclient"
	"github.com/AmbientWare/lazycloud/internal/compute"
	"github.com/AmbientWare/lazycloud/internal/database"
)

const (
	blockBatch      = 500
	blockPauseLimit = time.Minute
	// EC2 takes at most 200 values in one filter.
	blockFilterValues = 200
	blockUnseenPasses = 3

	tagBlockFleet     = "lazycloud:fleet"
	tagBlockVolume    = "lazycloud:block-volume"
	tagBlockSnapshot  = "lazycloud:block-snapshot"
	tagBlockWorkspace = "lazycloud:workspace"
	tagBlockDatabase  = "lazycloud:database"
)

type BlockVolumeFailureCode string

const (
	BlockVolumeCreateFailed        BlockVolumeFailureCode = "volume_error"
	BlockVolumeNoZone              BlockVolumeFailureCode = "no_zone"
	BlockVolumeWrongZone           BlockVolumeFailureCode = "zone_mismatch"
	BlockVolumeNoInstance          BlockVolumeFailureCode = "no_instance"
	BlockVolumeAttachedElsewhere   BlockVolumeFailureCode = "attached_elsewhere"
	BlockVolumeForeign             BlockVolumeFailureCode = "foreign_volume"
	BlockVolumeNoDevice            BlockVolumeFailureCode = "no_device"
	BlockVolumeHostNotTerminated   BlockVolumeFailureCode = "host_not_terminated"
	BlockVolumeStillAttached       BlockVolumeFailureCode = "still_attached"
	BlockVolumeNotListed           BlockVolumeFailureCode = "not_listed"
	BlockVolumeAccountUnauthorized BlockVolumeFailureCode = "account_unauthorized"
	BlockVolumeNotFound            BlockVolumeFailureCode = "not_found"
	BlockVolumeAttachStuck         BlockVolumeFailureCode = "attach_stuck"
	BlockVolumeFinalSnapshotFailed BlockVolumeFailureCode = "final_snapshot_failed"
	// BlockVolumeFilesystemNotGrown is the holder's report, not a step of
	// the pass, so only the holder's next grow or mount clears it.
	BlockVolumeFilesystemNotGrown BlockVolumeFailureCode = "filesystem_not_grown"
)

type blockPause struct {
	until time.Time
	wait  time.Duration
}

type blockGroup struct {
	connection *uuid.UUID
	region     string
}

func (g blockGroup) key() string {
	if g.connection == nil {
		return g.region
	}
	return g.region + " " + g.connection.String()
}

func (s *Storage) blockPaused(g blockGroup) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return time.Now().Before(s.blockPauses[g.key()].until)
}

func (s *Storage) pauseBlock(g blockGroup) {
	s.mu.Lock()
	defer s.mu.Unlock()
	wait := min(max(s.blockPauses[g.key()].wait*2, s.config.BlockVolumes.ThrottlePause), blockPauseLimit)
	s.blockPauses[g.key()] = blockPause{until: time.Now().Add(wait), wait: wait}
}

func (s *Storage) resumeBlock(g blockGroup) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.blockPauses, g.key())
}

func (s *Storage) blockRetryDelay(attempts int32) float64 {
	c := s.config.BlockVolumes
	delay := c.RetryBase
	for range min(attempts, 30) {
		if delay >= c.RetryCap {
			break
		}
		delay *= 2
	}
	return min(delay, c.RetryCap).Seconds()
}

func (s *Storage) blockClient(g blockGroup) *ec2.Client {
	cfg := s.config.BlockVolumes.AWS.Copy()
	cfg.Region = g.region
	if g.connection != nil {
		cfg.Credentials = s.connectionCredentials(*g.connection)
	}
	return ec2.NewFromConfig(cfg, func(o *ec2.Options) {
		if endpoint := s.config.BlockVolumes.Endpoint; endpoint != "" {
			o.BaseEndpoint = aws.String(endpoint)
		}
		o.HTTPClient = awsclient.ReadOnlyBodies(o.HTTPClient)
	})
}

func (s *Storage) blockTags(resource ec2types.ResourceType, key string, id, workspace uuid.UUID, db *uuid.UUID) []ec2types.TagSpecification {
	tags := []ec2types.Tag{
		{Key: aws.String(tagBlockFleet), Value: aws.String(s.config.BlockVolumes.Fleet)},
		{Key: aws.String(key), Value: aws.String(id.String())},
		{Key: aws.String(tagBlockWorkspace), Value: aws.String(workspace.String())},
	}
	if db != nil {
		tags = append(tags, ec2types.Tag{Key: aws.String(tagBlockDatabase), Value: aws.String(db.String())})
	}
	return []ec2types.TagSpecification{{ResourceType: resource, Tags: tags}}
}

func (s *Storage) blockTagFilters(key string, ids []string) []ec2types.Filter {
	filters := []ec2types.Filter{{Name: aws.String("tag:" + tagBlockFleet), Values: []string{s.config.BlockVolumes.Fleet}}}
	if ids == nil {
		return append(filters, ec2types.Filter{Name: aws.String("tag-key"), Values: []string{key}})
	}
	return append(filters, ec2types.Filter{Name: aws.String("tag:" + key), Values: ids})
}

func blockWaitOf(err error) (wait BlockVolumeWait, pause, waits bool) {
	var api smithy.APIError
	if !errors.As(err, &api) {
		return "", false, false
	}
	switch api.ErrorCode() {
	case "RequestLimitExceeded", "Throttling", "ThrottlingException":
		return BlockVolumeThrottled, true, true
	case "VolumeModificationRateExceeded", "SnapshotCreationPerVolumeRateExceeded", "ConcurrentSnapshotLimitExceeded":
		return BlockVolumeThrottled, false, true
	case "InsufficientVolumeCapacity":
		return BlockVolumeCapacity, false, true
	case "VolumeLimitExceeded", "MaxIOPSLimitExceeded", "SnapshotLimitExceeded", "PendingSnapshotLimitExceeded":
		return BlockVolumeQuota, false, true
	}
	return "", false, false
}

func blockRefusal(err error) (code, message string, refused bool) {
	if refusal, ok := errors.AsType[*apitypes.Error](err); ok && refusal.Code == apitypes.Conflict {
		return string(BlockVolumeAccountUnauthorized), refusal.Message, true
	}
	var api smithy.APIError
	if !errors.As(err, &api) {
		return "", "", false
	}
	var response *awshttp.ResponseError
	if errors.As(err, &response) && response.HTTPStatusCode() >= 500 {
		return "", "", false
	}
	return api.ErrorCode(), api.ErrorMessage(), true
}

func tagValue(tags []ec2types.Tag, key string) string {
	for _, t := range tags {
		if aws.ToString(t.Key) == key {
			return aws.ToString(t.Value)
		}
	}
	return ""
}

type BlockVolumePass struct {
	Skipped bool
	Moved   int
	More    bool
}

// ActuateBlockVolumes advances every block volume and snapshot with a step
// due. Invariant: one scheduler runs it at a time, under the session lock
// storage.block_volumes on a connection of session, and each EC2 result is
// written only if the row still has the state and version the step read.
// EC2 takes no client token for a snapshot, so two passes at once would
// take two. Every statement of the pass runs on the connection that holds
// the lock, so a pass never waits for a second connection while it keeps one.
// A volume leaves a host only after its holder released it, which the
// host sends once the container exited and no mount of the filesystem is
// left, or after compute confirmed the host's instance terminated. Only
// then does it detach, by force once DetachForceAfter passed, and it is
// attached elsewhere only once EC2 shows it available with no attachment.
// A volume is never detached from a running host that has not released
// it, so a silent host keeps its volumes until compute ends its instance.
func (s *Storage) ActuateBlockVolumes(ctx context.Context, session *pgxpool.Pool, logger *slog.Logger) (BlockVolumePass, error) {
	if !s.config.BlockVolumes.supported() {
		return BlockVolumePass{}, nil
	}
	conn, err := session.Acquire(ctx)
	if err != nil {
		return BlockVolumePass{}, fmt.Errorf("acquire block volume connection: %w", err)
	}
	defer conn.Release()
	locked, err := New(conn).TryBlockVolumeLock(ctx)
	if err != nil {
		return BlockVolumePass{}, fmt.Errorf("try block volume lock: %w", err)
	}
	if !locked {
		return BlockVolumePass{Skipped: true}, nil
	}
	defer func() {
		if err := New(conn).ReleaseBlockVolumeLock(context.WithoutCancel(ctx)); err != nil {
			_ = conn.Conn().Close(context.WithoutCancel(ctx))
		}
	}()
	var out BlockVolumePass
	volumesErr := s.actuateVolumes(ctx, conn, logger, &out)
	snapshotsErr := s.actuateSnapshots(ctx, New(conn), logger, &out)
	return out, errors.Join(volumesErr, snapshotsErr)
}

func (s *Storage) actuateVolumes(ctx context.Context, conn *pgxpool.Conn, logger *slog.Logger, out *BlockVolumePass) error {
	q := New(conn)
	var after uuid.UUID
	for ctx.Err() == nil {
		rows, err := q.ActiveBlockVolumes(ctx, ActiveBlockVolumesParams{After: after, MaxRows: blockBatch})
		if err != nil {
			return fmt.Errorf("read active block volumes: %w", err)
		}
		groups := map[string][]ActiveBlockVolumesRow{}
		var order []blockGroup
		for _, r := range rows {
			g := blockGroup{connection: r.ConnectionID}
			switch {
			case r.Region != nil:
				g.region = *r.Region
			case r.WantRegion != nil:
				g.region = *r.WantRegion
			}
			if _, seen := groups[g.key()]; !seen {
				order = append(order, g)
			}
			groups[g.key()] = append(groups[g.key()], r)
		}
		for _, g := range order {
			if s.blockPaused(g) {
				continue
			}
			p := &volumePass{
				s: s, db: conn, q: q, logger: logger, group: g, client: s.blockClient(g), out: out,
				byID: map[string]ec2types.Volume{}, byRow: map[string]ec2types.Volume{},
			}
			p.run(ctx, groups[g.key()])
		}
		if len(rows) < blockBatch {
			return nil
		}
		after = rows[len(rows)-1].ID
	}
	return nil
}

type volumePass struct {
	s      *Storage
	db     *pgxpool.Conn
	q      *Queries
	logger *slog.Logger
	group  blockGroup
	client *ec2.Client
	out    *BlockVolumePass
	byID   map[string]ec2types.Volume
	byRow  map[string]ec2types.Volume
}

func (p *volumePass) run(ctx context.Context, rows []ActiveBlockVolumesRow) {
	if err := p.observe(ctx, rows); err != nil {
		if ctx.Err() != nil {
			return
		}
		_, _, waits := blockWaitOf(err)
		if _, _, refused := blockRefusal(err); !waits && !refused {
			p.logger.WarnContext(ctx, "observe block volumes", "account", p.group.key(), "error", err)
			return
		}
		paused := false
		for _, r := range rows {
			paused = p.record(ctx, r, err) || paused
		}
		if paused {
			p.s.pauseBlock(p.group)
		}
		return
	}
	for _, r := range rows {
		err := p.step(ctx, r)
		if err == nil && r.Wait != nil {
			err = p.q.ClearBlockVolumeWait(ctx, ClearBlockVolumeWaitParams{ID: r.ID, State: r.State, Version: r.Version})
		}
		switch {
		case err == nil:
		case ctx.Err() != nil:
			return
		case p.record(ctx, r, err):
			p.s.pauseBlock(p.group)
			return
		}
	}
	p.s.resumeBlock(p.group)
}

func (p *volumePass) record(ctx context.Context, r ActiveBlockVolumesRow, err error) (pause bool) {
	var recordErr error
	if wait, pauses, waits := blockWaitOf(err); waits {
		pause = pauses
		delay := 0.0
		if !pauses {
			delay = p.s.blockRetryDelay(r.Attempts)
		}
		recordErr = p.q.SetBlockVolumeWait(ctx, SetBlockVolumeWaitParams{
			ID: r.ID, State: r.State, Version: r.Version, Wait: new(string(wait)), DelaySeconds: delay,
			Counted: wait != BlockVolumeThrottled,
		})
	} else if code, message, refused := blockRefusal(err); refused {
		recordErr = p.fail(ctx, r, BlockVolumeFailureCode(code), message)
	} else {
		p.logger.WarnContext(ctx, "block volume step", "volume", r.ID.String(), "state", r.State, "error", err)
	}
	if recordErr != nil {
		p.logger.ErrorContext(ctx, "record block volume step", "volume", r.ID.String(), "error", recordErr)
	}
	return pause
}

func (p *volumePass) observe(ctx context.Context, rows []ActiveBlockVolumesRow) error {
	var ids, tagged []string
	for _, r := range rows {
		switch {
		case r.Ec2VolumeID != nil:
			ids = append(ids, *r.Ec2VolumeID)
		case BlockVolumeState(r.State) == BlockVolumeCreating || BlockVolumeState(r.State) == BlockVolumeDeleting:
			tagged = append(tagged, r.ID.String())
		}
	}
	for chunk := range slices.Chunk(ids, blockFilterValues) {
		volumes, err := p.describe(ctx, []ec2types.Filter{{Name: aws.String("volume-id"), Values: chunk}})
		if err != nil {
			return err
		}
		for _, v := range volumes {
			p.byID[aws.ToString(v.VolumeId)] = v
		}
	}
	for chunk := range slices.Chunk(tagged, blockFilterValues) {
		volumes, err := p.describe(ctx, p.s.blockTagFilters(tagBlockVolume, chunk))
		if err != nil {
			return err
		}
		for _, v := range volumes {
			if v.State != ec2types.VolumeStateDeleted {
				p.byRow[tagValue(v.Tags, tagBlockVolume)] = v
			}
		}
	}
	return nil
}

func (p *volumePass) describe(ctx context.Context, filters []ec2types.Filter) ([]ec2types.Volume, error) {
	var out []ec2types.Volume
	pages := ec2.NewDescribeVolumesPaginator(p.client, &ec2.DescribeVolumesInput{Filters: filters})
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx)
		if err != nil {
			return nil, fmt.Errorf("describe volumes: %w", err)
		}
		out = append(out, page.Volumes...)
	}
	return out, nil
}

func (p *volumePass) find(r ActiveBlockVolumesRow) (ec2types.Volume, bool) {
	if r.Ec2VolumeID != nil {
		v, ok := p.byID[*r.Ec2VolumeID]
		return v, ok && v.State != ec2types.VolumeStateDeleted
	}
	v, ok := p.byRow[r.ID.String()]
	return v, ok
}

func (p *volumePass) gone(ctx context.Context, volume string) (bool, error) {
	out, err := p.client.DescribeVolumes(ctx, &ec2.DescribeVolumesInput{VolumeIds: []string{volume}})
	var api smithy.APIError
	if errors.As(err, &api) && api.ErrorCode() == "InvalidVolume.NotFound" {
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("describe volume %s: %w", volume, err)
	}
	return len(out.Volumes) == 1 && out.Volumes[0].State == ec2types.VolumeStateDeleted, nil
}

type blockMove struct {
	region, zone, ec2Volume *string
	sizeGiB                 *int32
	attachHost              *uuid.UUID
	unattached              bool
	formatted               bool
	wakeHost                *uuid.UUID
	failure                 BlockVolumeFailureCode
	message                 string
}

func (p *volumePass) move(ctx context.Context, r ActiveBlockVolumesRow, to BlockVolumeState, m blockMove) error {
	params := MoveBlockVolumeParams{
		ID: r.ID, FromState: r.State, Version: r.Version, ToState: string(to),
		Region: m.region, Zone: m.zone, Ec2VolumeID: m.ec2Volume, SizeGib: m.sizeGiB, AttachHostID: m.attachHost,
		Unattached: m.unattached, Formatted: m.formatted,
	}
	if m.failure != "" {
		params.FailureCode, params.FailureMessage = new(string(m.failure)), &m.message
	}
	err := pgx.BeginFunc(ctx, p.db, func(tx pgx.Tx) error {
		n, err := p.q.WithTx(tx).MoveBlockVolume(ctx, params)
		if err != nil || n == 0 {
			return err
		}
		p.out.Moved++
		p.out.More = true
		if m.wakeHost != nil {
			return database.Notify(ctx, tx, database.ChannelHost, m.wakeHost.String())
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("move block volume %s to %s: %w", r.ID, to, err)
	}
	return nil
}

func (p *volumePass) fail(ctx context.Context, r ActiveBlockVolumesRow, code BlockVolumeFailureCode, message string) error {
	p.logger.WarnContext(ctx, "block volume failure", "volume", r.ID.String(), "state", r.State, "code", string(code), "reason", message)
	return p.q.SetBlockVolumeFailure(ctx, SetBlockVolumeFailureParams{
		ID: r.ID, State: r.State, Version: r.Version, Code: new(string(code)),
		Message: new(database.Truncate(message, maxFailureMessage)), DelaySeconds: p.s.blockRetryDelay(r.Attempts),
	})
}

func (p *volumePass) blocked(ctx context.Context, r ActiveBlockVolumesRow, code BlockVolumeFailureCode, message string) error {
	failed, err := p.q.NoteBlockVolumeBlocked(ctx, NoteBlockVolumeBlockedParams{
		ID: r.ID, State: r.State, Version: r.Version, Code: new(string(code)), Message: &message,
		GraceSeconds: p.s.config.BlockVolumes.BlockedGrace.Seconds(),
	})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return nil
	case err != nil:
		return fmt.Errorf("record blocked block volume %s: %w", r.ID, err)
	case failed && (r.FailureCode == nil || *r.FailureCode != string(code)):
		p.logger.WarnContext(ctx, "block volume failure", "volume", r.ID.String(), "state", r.State, "code", string(code), "reason", message)
	case !failed && !r.Blocked:
		p.logger.InfoContext(ctx, "block volume waits", "volume", r.ID.String(), "state", r.State, "code", string(code), "reason", message)
	}
	return nil
}

// unseen handles EC2 reporting no such volume. That alone proves nothing
// about a volume EC2 just made, so the row goes only after the answer held
// across several passes and the configured floor.
func (p *volumePass) unseen(ctx context.Context, r ActiveBlockVolumesRow) error {
	state := BlockVolumeState(r.State)
	if state == BlockVolumeDeleting && r.DeleteCalled {
		return p.remove(ctx, r)
	}
	gone, err := p.q.NoteBlockVolumeUnseen(ctx, NoteBlockVolumeUnseenParams{
		ID: r.ID, State: r.State, Version: r.Version, Passes: blockUnseenPasses,
		FloorSeconds: p.s.config.BlockVolumes.LostAfter.Seconds(),
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("record unseen block volume %s: %w", r.ID, err)
	}
	message := "EC2 reports no volume for this row"
	if r.Ec2VolumeID != nil {
		message = "EC2 reports no volume " + *r.Ec2VolumeID
	}
	switch {
	case !gone && r.Ec2VolumeID == nil:
		return nil
	case !gone:
		return p.blocked(ctx, r, BlockVolumeNotFound, message+"; a volume it just made can take a while to show")
	case state == BlockVolumeDeleting:
		return p.remove(ctx, r)
	}
	message += " after repeated checks"
	p.logger.ErrorContext(ctx, "block volume lost", "volume", r.ID.String(), "state", r.State, "reason", message)
	return p.move(ctx, r, BlockVolumeLost, blockMove{unattached: true, failure: BlockVolumeNotFound, message: message})
}

func (p *volumePass) stepLost(ctx context.Context, r ActiveBlockVolumesRow, v ec2types.Volume, seen bool) error {
	switch {
	case !seen && r.DeleteRequested:
		return p.remove(ctx, r)
	case !seen:
		return p.q.DeferBlockVolume(ctx, DeferBlockVolumeParams{
			ID: r.ID, State: r.State, Version: r.Version, DelaySeconds: p.s.config.BlockVolumes.RetryCap.Seconds(),
		})
	case r.DeleteRequested:
		return p.move(ctx, r, BlockVolumeDeleting, blockMove{})
	case unattached(v):
		p.logger.WarnContext(ctx, "EC2 lists a lost block volume again", "volume", r.ID.String(), "ec2_volume", aws.ToString(v.VolumeId))
		return p.move(ctx, r, BlockVolumeCreating, blockMove{})
	}
	return p.fail(ctx, r, BlockVolumeAttachedElsewhere,
		"EC2 lists the volume again and in use; it is tracked again once EC2 shows it available")
}

func (p *volumePass) finalFailed(ctx context.Context, r ActiveBlockVolumesRow) error {
	if r.FinalEc2SnapshotID != nil {
		_, err := p.client.DeleteSnapshot(ctx, &ec2.DeleteSnapshotInput{SnapshotId: r.FinalEc2SnapshotID})
		var api smithy.APIError
		if err != nil && (!errors.As(err, &api) || api.ErrorCode() != "InvalidSnapshot.NotFound") {
			return fmt.Errorf("delete failed final snapshot: %w", err)
		}
	}
	if err := p.q.RetryBlockVolumeSnapshot(ctx, *r.FinalSnapshotID); err != nil {
		return fmt.Errorf("retry final snapshot %s: %w", *r.FinalSnapshotID, err)
	}
	p.out.More = true
	return p.fail(ctx, r, BlockVolumeFinalSnapshotFailed, "the volume's final snapshot failed, so the volume is kept while another is taken")
}

func (p *volumePass) calm(ctx context.Context, r ActiveBlockVolumesRow) error {
	holders := r.FailureCode != nil && BlockVolumeFailureCode(*r.FailureCode) == BlockVolumeFilesystemNotGrown
	if r.Wait == nil && (r.FailureCode == nil || holders) && !r.Blocked {
		return nil
	}
	return p.q.ClearBlockVolumeTrouble(ctx, ClearBlockVolumeTroubleParams{ID: r.ID, State: r.State, Version: r.Version})
}

func (p *volumePass) remove(ctx context.Context, r ActiveBlockVolumesRow) error {
	n, err := p.q.DeleteBlockVolumeRow(ctx, DeleteBlockVolumeRowParams{ID: r.ID, State: r.State, Version: r.Version})
	if err != nil {
		return fmt.Errorf("remove block volume %s: %w", r.ID, err)
	}
	p.out.Moved += int(n)
	return nil
}

func sameHost(a, b *uuid.UUID) bool { return a != nil && b != nil && *a == *b }

func attachment(v ec2types.Volume) *ec2types.VolumeAttachment {
	if len(v.Attachments) == 0 {
		return nil
	}
	return &v.Attachments[0]
}

func unattached(v ec2types.Volume) bool {
	return v.State == ec2types.VolumeStateAvailable && len(v.Attachments) == 0
}

func (p *volumePass) step(ctx context.Context, r ActiveBlockVolumesRow) error {
	state := BlockVolumeState(r.State)
	if state == BlockVolumePending {
		return p.stepPending(ctx, r)
	}
	v, seen := p.find(r)
	if seen && tagValue(v.Tags, tagBlockVolume) != r.ID.String() {
		return p.fail(ctx, r, BlockVolumeForeign, fmt.Sprintf("EC2 volume %s does not carry this volume's tag, so it is left alone", aws.ToString(v.VolumeId)))
	}
	switch {
	case state == BlockVolumeLost:
		return p.stepLost(ctx, r, v, seen)
	case !seen && r.Ec2VolumeID != nil:
		gone, err := p.gone(ctx, *r.Ec2VolumeID)
		switch {
		case err != nil:
			return err
		case !gone:
			return p.blocked(ctx, r, BlockVolumeNotListed, "EC2 does not list volume "+*r.Ec2VolumeID+" yet")
		}
		return p.unseen(ctx, r)
	case seen && r.Unseen > 0:
		if err := p.q.NoteBlockVolumeSeen(ctx, r.ID); err != nil {
			return fmt.Errorf("record seen block volume %s: %w", r.ID, err)
		}
	}
	if r.DeleteRequested && r.FinalState != nil && BlockVolumeSnapshotState(*r.FinalState) == BlockVolumeSnapshotFailed {
		return p.finalFailed(ctx, r)
	}
	switch state {
	case BlockVolumeCreating:
		return p.stepCreating(ctx, r, v, seen)
	case BlockVolumeAvailable:
		return p.stepAvailable(ctx, r)
	case BlockVolumeAttaching:
		return p.stepAttaching(ctx, r, v)
	case BlockVolumeAttached, BlockVolumeReleased:
		return p.stepAttached(ctx, r, v)
	case BlockVolumeDetaching:
		return p.stepDetaching(ctx, r, v)
	case BlockVolumeDeleting:
		return p.stepDeleting(ctx, r, v, seen)
	case BlockVolumePending, BlockVolumeLost:
	}
	return nil
}

func (p *volumePass) stepPending(ctx context.Context, r ActiveBlockVolumesRow) error {
	switch {
	case r.DeleteRequested:
		return p.remove(ctx, r)
	case r.WantHostID == nil:
		return p.calm(ctx, r)
	case aws.ToString(r.WantRegion) == "" || aws.ToString(r.WantZone) == "":
		return p.fail(ctx, r, BlockVolumeNoZone, "the host the database was placed on is in no availability zone")
	case r.Region != nil && *r.Region != *r.WantRegion:
		return p.fail(ctx, r, BlockVolumeWrongZone, fmt.Sprintf("the backup is in %s and the database was placed in %s", *r.Region, *r.WantRegion))
	}
	return p.move(ctx, r, BlockVolumeCreating, blockMove{region: r.WantRegion, zone: r.WantZone})
}

func (p *volumePass) stepCreating(ctx context.Context, r ActiveBlockVolumesRow, v ec2types.Volume, seen bool) error {
	switch {
	case r.DeleteRequested:
		return p.move(ctx, r, BlockVolumeDeleting, blockMove{})
	case !seen:
		return p.create(ctx, r)
	case r.Ec2VolumeID == nil:
		return p.move(ctx, r, BlockVolumeCreating, blockMove{ec2Volume: v.VolumeId})
	case v.State == ec2types.VolumeStateAvailable:
		restored := r.SourceEc2SnapshotID != nil || aws.ToString(v.SnapshotId) != ""
		return p.move(ctx, r, BlockVolumeAvailable, blockMove{sizeGiB: v.Size, formatted: restored})
	case v.State == ec2types.VolumeStateError:
		return p.fail(ctx, r, BlockVolumeCreateFailed, "EC2 could not create the volume")
	}
	return nil
}

func (p *volumePass) create(ctx context.Context, r ActiveBlockVolumesRow) error {
	// The row id is the client token, and EC2 refuses a token replayed
	// with other parameters, so every parameter here is fixed once the row
	// is creating: growth to target_gib follows as a modification.
	out, err := p.client.CreateVolume(ctx, &ec2.CreateVolumeInput{
		AvailabilityZone: r.Zone, ClientToken: aws.String(r.ID.String()), VolumeType: ec2types.VolumeTypeGp3,
		Size: aws.Int32(r.SizeGib), Iops: aws.Int32(r.Iops), Throughput: aws.Int32(r.Throughput), Encrypted: aws.Bool(true),
		SnapshotId:        r.SourceEc2SnapshotID,
		TagSpecifications: p.s.blockTags(ec2types.ResourceTypeVolume, tagBlockVolume, r.ID, r.WorkspaceID, r.DatabaseID),
	})
	if err != nil {
		return fmt.Errorf("create volume: %w", err)
	}
	return p.move(ctx, r, BlockVolumeCreating, blockMove{ec2Volume: out.VolumeId})
}

func (p *volumePass) stepAvailable(ctx context.Context, r ActiveBlockVolumesRow) error {
	switch {
	case r.DeleteRequested:
		return p.move(ctx, r, BlockVolumeDeleting, blockMove{})
	case r.WantHostID == nil:
		return p.calm(ctx, r)
	case aws.ToString(r.WantZone) != aws.ToString(r.Zone):
		return p.fail(ctx, r, BlockVolumeWrongZone, fmt.Sprintf("the volume is in %s and the database was placed in %s",
			aws.ToString(r.Zone), aws.ToString(r.WantZone)))
	}
	return p.move(ctx, r, BlockVolumeAttaching, blockMove{attachHost: r.WantHostID})
}

func (p *volumePass) stepAttaching(ctx context.Context, r ActiveBlockVolumesRow, v ec2types.Volume) error {
	a := attachment(v)
	switch {
	case a == nil && unattached(v) && !sameHost(r.WantHostID, r.AttachHostID):
		return p.move(ctx, r, BlockVolumeAvailable, blockMove{unattached: true})
	case a == nil && !unattached(v):
		return p.blocked(ctx, r, BlockVolumeAttachStuck, "EC2 shows the volume "+string(v.State)+" with no attachment, so it cannot be attached yet")
	case a == nil && r.AttachInstanceID == nil:
		return p.fail(ctx, r, BlockVolumeNoInstance, "the host the database was placed on has no EC2 instance")
	case a == nil:
		return p.attach(ctx, r, v)
	case aws.ToString(a.InstanceId) != aws.ToString(r.AttachInstanceID):
		return p.fail(ctx, r, BlockVolumeAttachedElsewhere, "the volume is attached to instance "+aws.ToString(a.InstanceId)+
			" and stays there until that instance is terminated")
	case a.State == ec2types.VolumeAttachmentStateAttached:
		return p.move(ctx, r, BlockVolumeReleased, blockMove{wakeHost: r.AttachHostID})
	}
	return p.blocked(ctx, r, BlockVolumeAttachStuck,
		"EC2 shows the attachment to instance "+aws.ToString(a.InstanceId)+" still "+string(a.State))
}

func (p *volumePass) attach(ctx context.Context, r ActiveBlockVolumesRow, v ec2types.Volume) error {
	instance := *r.AttachInstanceID
	volumes, err := p.describe(ctx, []ec2types.Filter{{Name: aws.String("attachment.instance-id"), Values: []string{instance}}})
	if err != nil {
		return err
	}
	used := map[string]bool{}
	for _, other := range volumes {
		for _, a := range other.Attachments {
			used[aws.ToString(a.Device)] = true
		}
	}
	device, free := freeDevice(used)
	if !free {
		return p.fail(ctx, r, BlockVolumeNoDevice, "instance "+instance+" has no free device name for the volume")
	}
	// EC2 refuses this call when the volume it names is no longer
	// available or the instance is gone, which is what stops a pass that
	// stalled after its read from attaching on stale facts.
	if _, err := p.client.AttachVolume(ctx, &ec2.AttachVolumeInput{
		VolumeId: v.VolumeId, InstanceId: aws.String(instance), Device: aws.String(device),
	}); err != nil {
		return fmt.Errorf("attach volume: %w", err)
	}
	return p.calm(ctx, r)
}

// freeDevice picks a name EC2 accepts for an EBS volume on Linux:
// /dev/sd[g-z], then /dev/xvdb[a-z]. Never /dev/sdf, where the node image's
// own data volume is. Placement keeps a host within its attachment limit.
func freeDevice(used map[string]bool) (string, bool) {
	var names []string
	for c := 'g'; c <= 'z'; c++ {
		names = append(names, "/dev/sd"+string(c))
	}
	for c := 'a'; c <= 'z'; c++ {
		names = append(names, "/dev/xvdb"+string(c))
	}
	for _, name := range names {
		if !used[name] {
			return name, true
		}
	}
	return "", false
}

func (p *volumePass) stepAttached(ctx context.Context, r ActiveBlockVolumesRow, v ec2types.Volume) error {
	leaving := r.AttachHostGone || r.DeleteRequested || (r.WantHostID != nil && !sameHost(r.WantHostID, r.AttachHostID))
	if !leaving {
		return p.grow(ctx, r, v)
	}
	if BlockVolumeState(r.State) != BlockVolumeReleased {
		terminated, err := compute.InstanceTerminated(ctx, p.db, compute.HostID(*r.AttachHostID))
		if err != nil {
			return fmt.Errorf("read attach host instance: %w", err)
		}
		instance := aws.ToString(r.AttachInstanceID)
		switch {
		case !terminated:
			return p.blocked(ctx, r, BlockVolumeHostNotTerminated,
				"the volume stays on its host until its container releases it or EC2 reports instance "+instance+" terminated")
		case !r.HolderStopped:
			return p.blocked(ctx, r, BlockVolumeStillAttached, "instance "+instance+" is terminated and its container still runs")
		}
	}
	if unattached(v) {
		return p.move(ctx, r, BlockVolumeAvailable, blockMove{unattached: true})
	}
	return p.move(ctx, r, BlockVolumeDetaching, blockMove{})
}

// stepDetaching starts the DetachForceAfter clock at the first detach EC2
// took, so the first detach EC2 sees is never a forced one.
func (p *volumePass) stepDetaching(ctx context.Context, r ActiveBlockVolumesRow, v ec2types.Volume) error {
	a := attachment(v)
	switch {
	case unattached(v):
		return p.move(ctx, r, BlockVolumeAvailable, blockMove{unattached: true})
	case a == nil:
		return p.blocked(ctx, r, BlockVolumeAttachStuck, "EC2 shows the volume "+string(v.State)+" with no attachment")
	case aws.ToString(a.InstanceId) != aws.ToString(r.AttachInstanceID):
		return p.fail(ctx, r, BlockVolumeAttachedElsewhere, "the volume is attached to instance "+aws.ToString(a.InstanceId)+
			", not to the host it is leaving")
	}
	instance := aws.ToString(a.InstanceId)
	force := r.DetachCalled && r.DetachingSeconds >= p.s.config.BlockVolumes.DetachForceAfter.Seconds()
	if a.State == ec2types.VolumeAttachmentStateDetaching && !force {
		if err := p.detachCalled(ctx, r); err != nil {
			return err
		}
		return p.blocked(ctx, r, BlockVolumeStillAttached, "EC2 is still detaching the volume from instance "+instance)
	}
	if force {
		p.logger.WarnContext(ctx, "forcing the detach of a released block volume", "volume", r.ID.String(),
			"instance", instance, "attachment", string(a.State))
	}
	_, err := p.client.DetachVolume(ctx, &ec2.DetachVolumeInput{VolumeId: v.VolumeId, InstanceId: a.InstanceId, Force: aws.Bool(force)})
	var api smithy.APIError
	switch {
	case errors.As(err, &api) && api.ErrorCode() == "IncorrectState":
		return nil
	case err != nil:
		return fmt.Errorf("detach volume: %w", err)
	case force:
		return p.blocked(ctx, r, BlockVolumeStillAttached, "EC2 has not finished detaching the volume from instance "+instance+
			", so the detach was forced")
	}
	if err := p.detachCalled(ctx, r); err != nil {
		return err
	}
	return p.calm(ctx, r)
}

func (p *volumePass) detachCalled(ctx context.Context, r ActiveBlockVolumesRow) error {
	if r.DetachCalled {
		return nil
	}
	if err := p.q.NoteBlockVolumeDetachCalled(ctx, NoteBlockVolumeDetachCalledParams{ID: r.ID, Version: r.Version}); err != nil {
		return fmt.Errorf("record block volume detach %s: %w", r.ID, err)
	}
	return nil
}

func (p *volumePass) grow(ctx context.Context, r ActiveBlockVolumesRow, v ec2types.Volume) error {
	switch {
	case r.TargetGib <= r.SizeGib:
		return p.calm(ctx, r)
	case aws.ToInt32(v.Size) > r.SizeGib:
		return p.move(ctx, r, BlockVolumeState(r.State), blockMove{sizeGiB: v.Size, wakeHost: r.AttachHostID})
	}
	_, err := p.client.ModifyVolume(ctx, &ec2.ModifyVolumeInput{VolumeId: v.VolumeId, Size: aws.Int32(r.TargetGib)})
	var api smithy.APIError
	if errors.As(err, &api) && api.ErrorCode() == "IncorrectModificationState" {
		return nil
	}
	if err != nil {
		return fmt.Errorf("grow volume: %w", err)
	}
	return p.calm(ctx, r)
}

func (p *volumePass) stepDeleting(ctx context.Context, r ActiveBlockVolumesRow, v ec2types.Volume, seen bool) error {
	switch {
	case r.SnapshotPending || (r.FinalState != nil && BlockVolumeSnapshotState(*r.FinalState) != BlockVolumeSnapshotReady):
		return nil
	case !seen:
		return p.unseen(ctx, r)
	case r.Ec2VolumeID == nil:
		return p.move(ctx, r, BlockVolumeDeleting, blockMove{ec2Volume: v.VolumeId})
	case v.State == ec2types.VolumeStateDeleting || v.State == ec2types.VolumeStateCreating:
		return nil
	case !unattached(v) && v.State != ec2types.VolumeStateError:
		return p.blocked(ctx, r, BlockVolumeStillAttached, "EC2 shows the volume in use, so it cannot be deleted yet")
	}
	if _, err := p.client.DeleteVolume(ctx, &ec2.DeleteVolumeInput{VolumeId: v.VolumeId}); err != nil {
		return fmt.Errorf("delete volume: %w", err)
	}
	if err := p.q.NoteBlockVolumeDeleteCalled(ctx, NoteBlockVolumeDeleteCalledParams{ID: r.ID, State: r.State, Version: r.Version}); err != nil {
		return fmt.Errorf("record block volume delete %s: %w", r.ID, err)
	}
	return p.calm(ctx, r)
}

type UnknownBlockStorage struct {
	Volumes   int
	Snapshots int
}

// ReportUnknownBlockStorage counts and logs the EC2 volumes and snapshots
// that carry this fleet's tags and have no row. It deletes nothing: a
// missing row is not proof that nobody needs the data.
func (s *Storage) ReportUnknownBlockStorage(ctx context.Context, logger *slog.Logger) (UnknownBlockStorage, error) {
	if !s.config.BlockVolumes.supported() {
		return UnknownBlockStorage{}, nil
	}
	rows, err := s.queries.BlockStorageGroups(ctx)
	if err != nil {
		return UnknownBlockStorage{}, fmt.Errorf("read block storage accounts: %w", err)
	}
	groups := make([]blockGroup, 0, len(rows)+len(s.config.BlockVolumes.Regions))
	seen := map[string]bool{}
	for _, region := range s.config.BlockVolumes.Regions {
		groups, seen[region] = append(groups, blockGroup{region: region}), true
	}
	for _, r := range rows {
		if g := (blockGroup{connection: r.ConnectionID, region: r.Region}); !seen[g.key()] {
			groups, seen[g.key()] = append(groups, g), true
		}
	}
	var out UnknownBlockStorage
	var errs []error
	for _, g := range groups {
		if s.blockPaused(g) {
			continue
		}
		if err := s.reportUnknown(ctx, logger, g, &out); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", g.key(), err))
		}
	}
	return out, errors.Join(errs...)
}

type taggedResource struct {
	id   string
	tags []ec2types.Tag
}

func (s *Storage) reportUnknown(ctx context.Context, logger *slog.Logger, g blockGroup, out *UnknownBlockStorage) error {
	client := s.blockClient(g)
	tagged := map[uuid.UUID]taggedResource{}
	volumes := ec2.NewDescribeVolumesPaginator(client, &ec2.DescribeVolumesInput{Filters: s.blockTagFilters(tagBlockVolume, nil)})
	for volumes.HasMorePages() {
		page, err := volumes.NextPage(ctx)
		if err != nil {
			return fmt.Errorf("list tagged volumes: %w", err)
		}
		for _, v := range page.Volumes {
			id, err := uuid.Parse(tagValue(v.Tags, tagBlockVolume))
			if err == nil && v.State != ec2types.VolumeStateDeleting && v.State != ec2types.VolumeStateDeleted {
				tagged[id] = taggedResource{aws.ToString(v.VolumeId), v.Tags}
			}
		}
	}
	n, err := logUnknown(ctx, logger, g, "volume", tagged, s.queries.KnownBlockVolumes)
	out.Volumes += n
	if err != nil {
		return err
	}
	tagged = map[uuid.UUID]taggedResource{}
	snapshots := ec2.NewDescribeSnapshotsPaginator(client, &ec2.DescribeSnapshotsInput{
		OwnerIds: []string{"self"}, Filters: s.blockTagFilters(tagBlockSnapshot, nil),
	})
	for snapshots.HasMorePages() {
		page, err := snapshots.NextPage(ctx)
		if err != nil {
			return fmt.Errorf("list tagged snapshots: %w", err)
		}
		for _, snapshot := range page.Snapshots {
			if id, err := uuid.Parse(tagValue(snapshot.Tags, tagBlockSnapshot)); err == nil {
				tagged[id] = taggedResource{aws.ToString(snapshot.SnapshotId), snapshot.Tags}
			}
		}
	}
	n, err = logUnknown(ctx, logger, g, "snapshot", tagged, s.queries.KnownBlockVolumeSnapshots)
	out.Snapshots += n
	return err
}

func logUnknown(ctx context.Context, logger *slog.Logger, g blockGroup, kind string, tagged map[uuid.UUID]taggedResource,
	known func(context.Context, []uuid.UUID) ([]uuid.UUID, error),
) (int, error) {
	if len(tagged) == 0 {
		return 0, nil
	}
	ids := make([]uuid.UUID, 0, len(tagged))
	for id := range tagged {
		ids = append(ids, id)
	}
	owned, err := known(ctx, ids)
	if err != nil {
		return 0, fmt.Errorf("read %s rows: %w", kind, err)
	}
	for _, id := range owned {
		delete(tagged, id)
	}
	for row, resource := range tagged {
		logger.WarnContext(ctx, "an EC2 "+kind+" carries block storage tags and has no row; it is left for an operator",
			kind, resource.id, "row", row.String(), "account", g.key(),
			"workspace", tagValue(resource.tags, tagBlockWorkspace), "database", tagValue(resource.tags, tagBlockDatabase))
	}
	return len(tagged), nil
}
