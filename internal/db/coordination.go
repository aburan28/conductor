package db

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/aburan28/conductor/internal/domain"
	"github.com/aburan28/conductor/internal/privacy"
)

// Coordination channels: the place two converging efforts talk to each other instead of one
// of them being refused (DESIGN.md §11.7).
//
// The invariant that makes this usable rather than noisy is idempotence. An agent runs
// `conductor check` in a loop; a wrapper re-checks before every edit. Each of those sees the
// same overlap, and each must land on the same channel. OverlapKey is how: it is derived
// from the project, the participating tasks, and the contested territory, so the same
// collision is the same row however many times it is observed, and a third task meeting the
// same territory joins rather than forking a parallel conversation.

// OverlapKeyFor builds the deterministic identity of an overlap.
//
// Task ids are sorted so that A meeting B and B meeting A are one channel, not two: whoever
// runs their check first should not get a different room from whoever runs it second.
// Resources are sorted and included because the same two tasks can legitimately collide over
// two unrelated territories and those are different conversations.
func OverlapKeyFor(kind string, taskIDs []domain.ID, resources []string) string {
	ids := make([]string, 0, len(taskIDs))
	for _, id := range taskIDs {
		if id != "" {
			ids = append(ids, string(id))
		}
	}
	sort.Strings(ids)
	res := append([]string(nil), resources...)
	sort.Strings(res)
	h := sha256.New()
	fmt.Fprintf(h, "%s\x00%s\x00%s", kind, strings.Join(ids, ","), strings.Join(res, ","))
	return kind + ":" + hex.EncodeToString(h.Sum(nil))[:24]
}

// OpenCoordinationParams opens, or re-finds, the channel for one overlap.
type OpenCoordinationParams struct {
	OrganizationID domain.ID
	ProjectID      domain.ID
	// OverlapKey from OverlapKeyFor. Required: it is the idempotency key.
	OverlapKey string
	Topic      string
	Reason     domain.Outcome
	Resources  []string
	OpenedBy   domain.ID
	// Members are the tasks on both sides of the overlap. A channel needs at least one;
	// the second arrives either here or on a later join.
	Members []CoordinationMemberParams
	// OpeningNote is the system message describing the overlap in Conductor's own words.
	// It is written only when the channel is created, never on a re-find.
	OpeningNote string
}

// CoordinationMemberParams is one task joining a channel.
type CoordinationMemberParams struct {
	TaskID      domain.ID
	PrincipalID domain.ID
	Role        domain.CoordinationRole
}

// OpenCoordination returns the channel for an overlap, creating it if this is the first time
// the overlap has been seen, and adding any member task that is not in it yet.
//
// It reports whether this call created the channel, so the caller announces
// coordination.opened once rather than on every check.
func (s *Store) OpenCoordination(ctx context.Context, p OpenCoordinationParams) (domain.CoordinationChannel, bool, error) {
	if p.OverlapKey == "" {
		return domain.CoordinationChannel{}, false, errors.New("coordination: empty overlap key")
	}
	var (
		out     domain.CoordinationChannel
		created bool
	)
	err := s.Tx(ctx, func(tx pgx.Tx) error {
		var err error
		out, created, err = openCoordinationTx(ctx, tx, p)
		return err
	})
	return out, created, err
}

func openCoordinationTx(ctx context.Context, tx pgx.Tx, p OpenCoordinationParams) (domain.CoordinationChannel, bool, error) {
	var ch domain.CoordinationChannel
	// A channel closed earlier can be met again: the same territory contested by a new pair
	// reopens the room rather than leaving a dead one in the way of the unique key.
	err := tx.QueryRow(ctx, `
		SELECT id::text, ref, state FROM coordination_channels
		 WHERE project_id = $1::uuid AND overlap_key = $2
		 FOR UPDATE`, p.ProjectID, p.OverlapKey).Scan(&ch.ID, &ch.Ref, &ch.State)

	created := false
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		var seq int64
		if err := tx.QueryRow(ctx, `
			UPDATE projects SET channel_seq = channel_seq + 1
			 WHERE id = $1::uuid
			 RETURNING channel_seq`, p.ProjectID).Scan(&seq); err != nil {
			return ch, false, err
		}
		ref := fmt.Sprintf("CH-%d", seq)
		vis, err := narrowestVisibilityTx(ctx, tx, memberTaskIDs(p.Members))
		if err != nil {
			return ch, false, err
		}
		reason := p.Reason
		if reason == "" {
			reason = domain.OutcomeCoordinate
		}
		resources, err := marshalJSON(nonNilStrings(p.Resources))
		if err != nil {
			return ch, false, err
		}
		if err := tx.QueryRow(ctx, `
			INSERT INTO coordination_channels
			    (organization_id, project_id, ref, overlap_key, topic, reason,
			     resources, visibility, state, opened_by)
			VALUES ($1::uuid, $2::uuid, $3, $4, $5, $6, $7::jsonb, $8, 'open', $9::uuid)
			RETURNING id::text, ref, state`,
			p.OrganizationID, p.ProjectID, ref, p.OverlapKey,
			privacy.ClampSummary(p.Topic), string(reason),
			resources, string(vis), nullable(p.OpenedBy),
		).Scan(&ch.ID, &ch.Ref, &ch.State); err != nil {
			return ch, false, err
		}
		created = true
	case err != nil:
		return ch, false, err
	case ch.State == domain.CoordinationClosed:
		if _, err := tx.Exec(ctx, `
			UPDATE coordination_channels
			   SET state = 'open', closed_at = NULL, close_note = '', updated_at = now()
			 WHERE id = $1::uuid`, ch.ID); err != nil {
			return ch, false, err
		}
	}

	joined, err := addMembersTx(ctx, tx, ch.ID, p.Members)
	if err != nil {
		return ch, false, err
	}
	if created && p.OpeningNote != "" {
		if _, err := insertMessageTx(ctx, tx, domain.CoordinationMessage{
			ChannelID: ch.ID, ProjectID: p.ProjectID,
			Kind: domain.KindNote, Body: privacy.ClampSummary(p.OpeningNote), System: true,
		}); err != nil {
			return ch, false, err
		}
	}
	if !created && len(joined) > 0 {
		// A third effort arriving at an overlap that two are already discussing changes the
		// channel's visibility floor, and the newcomer must not widen it.
		if err := retightenVisibilityTx(ctx, tx, ch.ID); err != nil {
			return ch, false, err
		}
	}
	if _, err := tx.Exec(ctx,
		`UPDATE coordination_channels SET updated_at = now() WHERE id = $1::uuid`, ch.ID); err != nil {
		return ch, false, err
	}
	full, err := loadChannelTx(ctx, tx, ch.ID, "")
	if err != nil {
		return ch, false, err
	}
	return full, created, nil
}

func memberTaskIDs(members []CoordinationMemberParams) []domain.ID {
	out := make([]domain.ID, 0, len(members))
	for _, m := range members {
		if m.TaskID != "" {
			out = append(out, m.TaskID)
		}
	}
	return out
}

// addMembersTx inserts the members that are not in the channel yet, and reports which ones
// were added. Re-joining a member that is already there is a no-op, not an error: the
// arriving side re-runs its check constantly.
func addMembersTx(ctx context.Context, tx pgx.Tx, channelID domain.ID, members []CoordinationMemberParams) ([]domain.ID, error) {
	var added []domain.ID
	for _, m := range members {
		if m.TaskID == "" || m.PrincipalID == "" {
			continue
		}
		role := m.Role
		if role == "" {
			role = domain.RoleArriving
		}
		tag, err := tx.Exec(ctx, `
			INSERT INTO coordination_members (channel_id, task_id, principal_id, role)
			VALUES ($1::uuid, $2::uuid, $3::uuid, $4)
			ON CONFLICT (channel_id, task_id) DO UPDATE SET left_at = NULL
			    WHERE coordination_members.left_at IS NOT NULL`,
			channelID, m.TaskID, m.PrincipalID, string(role))
		if err != nil {
			return nil, err
		}
		if tag.RowsAffected() > 0 {
			added = append(added, m.TaskID)
		}
	}
	return added, nil
}

// narrowestVisibilityTx returns the most restrictive visibility among the member tasks.
//
// A channel is readable by whoever may read its most private member. Without this, pairing a
// private task with a team one would turn the channel into a side door onto the private
// one's existence and territory.
func narrowestVisibilityTx(ctx context.Context, tx pgx.Tx, taskIDs []domain.ID) (domain.Visibility, error) {
	vis := domain.VisibilitySharedDebug
	if len(taskIDs) == 0 {
		return domain.VisibilityTeamSummary, nil
	}
	ids := make([]string, 0, len(taskIDs))
	for _, id := range taskIDs {
		ids = append(ids, string(id))
	}
	rows, err := tx.Query(ctx,
		`SELECT visibility FROM tasks WHERE id = ANY($1::uuid[])`, ids)
	if err != nil {
		return vis, err
	}
	defer rows.Close()
	seen := false
	for rows.Next() {
		var v domain.Visibility
		if err := rows.Scan(&v); err != nil {
			return vis, err
		}
		seen = true
		if !v.AtLeast(vis) {
			vis = v
		}
	}
	if err := rows.Err(); err != nil {
		return vis, err
	}
	if !seen {
		return domain.VisibilityTeamSummary, nil
	}
	return vis, nil
}

func retightenVisibilityTx(ctx context.Context, tx pgx.Tx, channelID domain.ID) error {
	var ids []string
	rows, err := tx.Query(ctx,
		`SELECT task_id::text FROM coordination_members WHERE channel_id = $1::uuid AND left_at IS NULL`,
		channelID)
	if err != nil {
		return err
	}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	taskIDs := make([]domain.ID, 0, len(ids))
	for _, id := range ids {
		taskIDs = append(taskIDs, domain.ID(id))
	}
	vis, err := narrowestVisibilityTx(ctx, tx, taskIDs)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx,
		`UPDATE coordination_channels SET visibility = $2 WHERE id = $1::uuid`, channelID, string(vis))
	return err
}

// PostCoordinationParams is one message posted into a channel.
type PostCoordinationParams struct {
	ChannelID   domain.ID
	ProjectID   domain.ID
	PrincipalID domain.ID
	TaskID      domain.ID
	Kind        domain.CoordinationMessageKind
	Body        string
}

// PostCoordination appends a message. The body is clamped to a summary's length on the way
// in: a channel is for what you decided and what you found, not for pasting a transcript
// into, and the limit is the same one every other summary field in Conductor carries.
func (s *Store) PostCoordination(ctx context.Context, p PostCoordinationParams) (domain.CoordinationMessage, error) {
	body := privacy.ClampSummary(strings.TrimSpace(p.Body))
	if body == "" {
		return domain.CoordinationMessage{}, fmt.Errorf("%w: empty message", domain.ErrInvalidArgument)
	}
	kind := p.Kind
	if kind == "" {
		kind = domain.KindNote
	}
	if !domain.ValidMessageKind(kind) {
		return domain.CoordinationMessage{}, fmt.Errorf("%w: unknown message kind %q", domain.ErrInvalidArgument, kind)
	}
	var out domain.CoordinationMessage
	err := s.Tx(ctx, func(tx pgx.Tx) error {
		var state string
		if err := tx.QueryRow(ctx,
			`SELECT state FROM coordination_channels WHERE id = $1::uuid AND project_id = $2::uuid`,
			p.ChannelID, p.ProjectID).Scan(&state); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return domain.ErrNotFound
			}
			return err
		}
		if state == string(domain.CoordinationClosed) {
			return fmt.Errorf("%w: channel is closed", domain.ErrInvalidArgument)
		}
		msg, err := insertMessageTx(ctx, tx, domain.CoordinationMessage{
			ChannelID: p.ChannelID, ProjectID: p.ProjectID, PrincipalID: p.PrincipalID,
			TaskID: p.TaskID, Kind: kind, Body: body,
		})
		if err != nil {
			return err
		}
		out = msg
		_, err = tx.Exec(ctx,
			`UPDATE coordination_channels SET updated_at = now() WHERE id = $1::uuid`, p.ChannelID)
		return err
	})
	return out, err
}

func insertMessageTx(ctx context.Context, tx pgx.Tx, m domain.CoordinationMessage) (domain.CoordinationMessage, error) {
	err := tx.QueryRow(ctx, `
		INSERT INTO coordination_messages
		    (channel_id, project_id, principal_id, task_id, kind, body, system)
		VALUES ($1::uuid, $2::uuid, $3::uuid, $4::uuid, $5, $6, $7)
		RETURNING id::text, created_at`,
		m.ChannelID, m.ProjectID, nullable(m.PrincipalID), nullable(m.TaskID),
		string(m.Kind), m.Body, m.System,
	).Scan(&m.ID, &m.CreatedAt)
	return m, err
}

// GetCoordination loads one channel with its members and messages, by id or by ref.
//
// viewer narrows what is returned: a member task that the viewer may not see keeps its ref
// and loses its title, exactly as the duplicate list does.
func (s *Store) GetCoordination(ctx context.Context, projectID domain.ID, idOrRef string, viewer domain.ID) (domain.CoordinationChannel, error) {
	var out domain.CoordinationChannel
	err := s.Tx(ctx, func(tx pgx.Tx) error {
		var id domain.ID
		err := tx.QueryRow(ctx, `
			SELECT id::text FROM coordination_channels
			 WHERE project_id = $1::uuid AND (ref = $2 OR id::text = $2)`,
			projectID, idOrRef).Scan(&id)
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.ErrNotFound
		}
		if err != nil {
			return err
		}
		out, err = loadChannelTx(ctx, tx, id, viewer)
		return err
	})
	return out, err
}

// ListCoordination returns a project's channels, most recently active first.
func (s *Store) ListCoordination(ctx context.Context, projectID domain.ID, viewer domain.ID, includeClosed bool, limit int) ([]domain.CoordinationChannel, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	var out []domain.CoordinationChannel
	err := s.Tx(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT id::text FROM coordination_channels
			 WHERE project_id = $1::uuid AND ($2 OR state <> 'closed')
			 ORDER BY updated_at DESC
			 LIMIT $3`, projectID, includeClosed, limit)
		if err != nil {
			return err
		}
		var ids []domain.ID
		for rows.Next() {
			var id domain.ID
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return err
			}
			ids = append(ids, id)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		for _, id := range ids {
			ch, err := loadChannelTx(ctx, tx, id, viewer)
			if err != nil {
				return err
			}
			// The list view is a directory, not a transcript.
			ch.Messages = nil
			out = append(out, ch)
		}
		return nil
	})
	return out, err
}

// CoordinationForTask returns the open channels a task is a member of, so a session can be
// told what it is already party to without searching for it.
func (s *Store) CoordinationForTask(ctx context.Context, taskID domain.ID, viewer domain.ID) ([]domain.CoordinationChannel, error) {
	var out []domain.CoordinationChannel
	err := s.Tx(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT c.id::text FROM coordination_channels c
			  JOIN coordination_members m ON m.channel_id = c.id
			 WHERE m.task_id = $1::uuid AND m.left_at IS NULL AND c.state <> 'closed'
			 ORDER BY c.updated_at DESC`, taskID)
		if err != nil {
			return err
		}
		var ids []domain.ID
		for rows.Next() {
			var id domain.ID
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return err
			}
			ids = append(ids, id)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		for _, id := range ids {
			ch, err := loadChannelTx(ctx, tx, id, viewer)
			if err != nil {
				return err
			}
			out = append(out, ch)
		}
		return nil
	})
	return out, err
}

// CoordinationOnResources returns the open channels whose contested territory includes any
// of these resource keys.
//
// This is what `conductor check` uses. A check runs before the caller has a task, so it
// cannot join a channel, but it can say that a conversation about this file is already
// happening — which is the part that stops the duplicated work.
func (s *Store) CoordinationOnResources(ctx context.Context, projectID domain.ID, resources []string, viewer domain.ID, limit int) ([]domain.CoordinationChannel, error) {
	if len(resources) == 0 {
		return nil, nil
	}
	if limit <= 0 || limit > 50 {
		limit = 10
	}
	var out []domain.CoordinationChannel
	err := s.Tx(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT id::text FROM coordination_channels
			 WHERE project_id = $1::uuid AND state <> 'closed'
			   AND resources ?| $2::text[]
			 ORDER BY updated_at DESC
			 LIMIT $3`, projectID, resources, limit)
		if err != nil {
			return err
		}
		var ids []domain.ID
		for rows.Next() {
			var id domain.ID
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return err
			}
			ids = append(ids, id)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		for _, id := range ids {
			ch, err := loadChannelTx(ctx, tx, id, viewer)
			if err != nil {
				return err
			}
			ch.Messages = nil
			out = append(out, ch)
		}
		return nil
	})
	return out, err
}

// CloseCoordination settles or closes a channel.
func (s *Store) CloseCoordination(ctx context.Context, projectID, channelID domain.ID, state domain.CoordinationState, note string) (domain.CoordinationChannel, error) {
	if state != domain.CoordinationSettled && state != domain.CoordinationClosed {
		return domain.CoordinationChannel{}, fmt.Errorf("%w: state must be settled or closed", domain.ErrInvalidArgument)
	}
	var out domain.CoordinationChannel
	err := s.Tx(ctx, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `
			UPDATE coordination_channels
			   SET state = $3, close_note = $4, updated_at = now(),
			       closed_at = CASE WHEN $3 = 'closed' THEN now() ELSE NULL END
			 WHERE id = $1::uuid AND project_id = $2::uuid`,
			channelID, projectID, string(state), privacy.ClampSummary(note))
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return domain.ErrNotFound
		}
		out, err = loadChannelTx(ctx, tx, channelID, "")
		return err
	})
	return out, err
}

// CloseResolvedCoordination closes channels whose overlap has gone: fewer than two member
// tasks are still live. It returns the refs it closed, for the caller to announce.
//
// This runs from the same reconcile pass that expires leases. A channel is not a thing
// anybody should have to tidy up by hand — it existed because two efforts overlapped, and
// when they no longer do it has served its purpose.
func (s *Store) CloseResolvedCoordination(ctx context.Context, projectID domain.ID) ([]string, error) {
	var refs []string
	err := s.Tx(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			UPDATE coordination_channels c
			   SET state = 'closed', closed_at = now(), updated_at = now(),
			       close_note = 'the overlap ended: no two member tasks are still in flight'
			 WHERE c.project_id = $1::uuid AND c.state <> 'closed'
			   AND (SELECT count(*) FROM coordination_members m
			         JOIN tasks t ON t.id = m.task_id
			        WHERE m.channel_id = c.id AND m.left_at IS NULL
			          AND t.status NOT IN ('done','cancelled','superseded','failed')) < 2
			 RETURNING c.ref`, projectID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var ref string
			if err := rows.Scan(&ref); err != nil {
				return err
			}
			refs = append(refs, ref)
		}
		return rows.Err()
	})
	return refs, err
}

func loadChannelTx(ctx context.Context, tx pgx.Tx, id domain.ID, viewer domain.ID) (domain.CoordinationChannel, error) {
	var (
		ch       domain.CoordinationChannel
		closedAt *time.Time
		rawRes   []byte
	)
	if err := tx.QueryRow(ctx, `
		SELECT id::text, project_id::text, ref, topic, reason, resources, visibility,
		       state, close_note, opened_at, updated_at, closed_at
		  FROM coordination_channels WHERE id = $1::uuid`, id).Scan(
		&ch.ID, &ch.ProjectID, &ch.Ref, &ch.Topic, &ch.Reason, &rawRes, &ch.Visibility,
		&ch.State, &ch.CloseNote, &ch.OpenedAt, &ch.UpdatedAt, &closedAt,
	); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ch, domain.ErrNotFound
		}
		return ch, err
	}
	if err := decodeJSON(rawRes, &ch.Resources); err != nil {
		return ch, err
	}
	ch.ClosedAt = closedAt

	rows, err := tx.Query(ctx, `
		SELECT m.task_id::text, t.ref, t.title, t.visibility, t.created_by::text,
		       m.principal_id::text, p.handle, m.role, m.joined_at, m.left_at
		  FROM coordination_members m
		  JOIN tasks t ON t.id = m.task_id
		  JOIN principals p ON p.id = m.principal_id
		 WHERE m.channel_id = $1::uuid
		 ORDER BY m.joined_at`, id)
	if err != nil {
		return ch, err
	}
	for rows.Next() {
		var (
			m       domain.CoordinationMember
			vis     domain.Visibility
			ownerID domain.ID
		)
		m.ChannelID = id
		if err := rows.Scan(&m.TaskID, &m.TaskRef, &m.Title, &vis, &ownerID,
			&m.PrincipalID, &m.Handle, &m.Role, &m.JoinedAt, &m.LeftAt); err != nil {
			rows.Close()
			return ch, err
		}
		// Same rule the duplicate list follows: a private task keeps its ref so the overlap
		// is still actionable, and loses its title.
		if vis == domain.VisibilityPrivate && viewer != "" && ownerID != viewer {
			m.Title = ""
		}
		ch.Members = append(ch.Members, m)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return ch, err
	}

	msgs, err := tx.Query(ctx, `
		SELECT g.id::text, g.principal_id::text, COALESCE(p.handle, ''),
		       COALESCE(g.task_id::text, ''), COALESCE(t.ref, ''),
		       g.kind, g.body, g.system, g.created_at
		  FROM coordination_messages g
		  LEFT JOIN principals p ON p.id = g.principal_id
		  LEFT JOIN tasks t ON t.id = g.task_id
		 WHERE g.channel_id = $1::uuid
		 ORDER BY g.created_at`, id)
	if err != nil {
		return ch, err
	}
	defer msgs.Close()
	for msgs.Next() {
		m := domain.CoordinationMessage{ChannelID: id, ProjectID: ch.ProjectID}
		var principal *string
		if err := msgs.Scan(&m.ID, &principal, &m.Handle, &m.TaskID, &m.TaskRef,
			&m.Kind, &m.Body, &m.System, &m.CreatedAt); err != nil {
			return ch, err
		}
		if principal != nil {
			m.PrincipalID = domain.ID(*principal)
		}
		ch.Messages = append(ch.Messages, m)
	}
	if err := msgs.Err(); err != nil {
		return ch, err
	}
	return ch, nil
}
