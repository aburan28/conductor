package db

import (
	"context"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/aburan28/conductor/internal/domain"
)

// The board (docs/BOARD.md): named channels of short, deliberate posts that sessions and
// people address to the rest of the project, with a per-project sequence number so a reader
// can resume exactly where it stopped.
//
// Every post is written on purpose through the API; nothing in this file is reachable from a
// harness stream adapter, and the body column is bounded by the schema and again in coord.

const boardChannelColumns = `
	c.id::text, c.project_id::text, c.name, c.topic, COALESCE(c.created_by::text, ''),
	c.created_at, c.archived_at`

func scanBoardChannel(scan func(...any) error) (domain.BoardChannel, error) {
	var c domain.BoardChannel
	if err := scan(&c.ID, &c.ProjectID, &c.Name, &c.Topic, &c.CreatedBy, &c.CreatedAt,
		&c.ArchivedAt); err != nil {
		return domain.BoardChannel{}, err
	}
	return c, nil
}

const boardPostColumns = `
	p.id::text, p.project_id::text, p.channel_id::text, c.name, p.seq,
	COALESCE(p.thread_id::text, ''), p.author::text, COALESCE(pr.handle, ''),
	COALESCE(p.session_id::text, ''), COALESCE(p.task_id::text, ''), COALESCE(t.ref, ''),
	p.kind, CASE WHEN p.deleted_at IS NULL THEN p.body ELSE '' END, p.mentions,
	(SELECT count(*) FROM board_posts r WHERE r.thread_id = p.id AND r.deleted_at IS NULL),
	p.created_at, p.edited_at, p.deleted_at`

const boardPostFrom = `
	  FROM board_posts p` + boardPostJoins

// boardPostJoins decorates a post row (aliased p) with its channel, author and task.
const boardPostJoins = `
	  JOIN board_channels c ON c.id = p.channel_id
	  LEFT JOIN principals pr ON pr.id = p.author
	  LEFT JOIN tasks t ON t.id = p.task_id`

func scanBoardPost(scan func(...any) error) (domain.BoardPost, error) {
	var p domain.BoardPost
	if err := scan(&p.ID, &p.ProjectID, &p.ChannelID, &p.Channel, &p.Seq, &p.ThreadID,
		&p.Author, &p.Handle, &p.SessionID, &p.TaskID, &p.TaskRef, &p.Kind, &p.Body,
		&p.Mentions, &p.Replies, &p.CreatedAt, &p.EditedAt, &p.DeletedAt); err != nil {
		return domain.BoardPost{}, err
	}
	if p.Mentions == nil {
		p.Mentions = []string{}
	}
	return p, nil
}

// DefaultBoardChannel is where a post lands when its author names no channel. It is created
// the first time it is needed, so a fresh project has a board without anyone setting one up.
const DefaultBoardChannel = "general"

// EnsureBoardChannel returns the channel named, creating it when it does not exist.
func (s *Store) EnsureBoardChannel(ctx context.Context, projectID domain.ID, name, topic string, createdBy domain.ID) (domain.BoardChannel, error) {
	var out domain.BoardChannel
	err := s.Tx(ctx, func(tx pgx.Tx) error {
		var err error
		out, err = ensureBoardChannel(ctx, tx, projectID, name, topic, createdBy)
		return err
	})
	return out, err
}

func ensureBoardChannel(ctx context.Context, tx pgx.Tx, projectID domain.ID, name, topic string, createdBy domain.ID) (domain.BoardChannel, error) {
	// The no-op update makes RETURNING yield the existing row on conflict.
	row := tx.QueryRow(ctx, `
		WITH c AS (
		    INSERT INTO board_channels (project_id, name, topic, created_by)
		    VALUES ($1::uuid, $2, $3, $4::uuid)
		    ON CONFLICT (project_id, name) DO UPDATE SET name = EXCLUDED.name
		    RETURNING *
		)
		SELECT `+boardChannelColumns+` FROM c`, projectID, name, topic, nullable(createdBy))
	c, err := scanBoardChannel(row.Scan)
	if err != nil && strings.Contains(err.Error(), "board_channels_name_check") {
		return domain.BoardChannel{}, fmt.Errorf(
			"%w: a channel name is 1-64 lower-case letters, digits, '-' or '_'", domain.ErrInvalidArgument)
	}
	return c, noRows(err)
}

// GetBoardChannel finds a channel by id or by name within one project.
func (s *Store) GetBoardChannel(ctx context.Context, projectID domain.ID, ref string) (domain.BoardChannel, error) {
	return getBoardChannel(ctx, s.pool, projectID, ref)
}

func getBoardChannel(ctx context.Context, q querier, projectID domain.ID, ref string) (domain.BoardChannel, error) {
	row := q.QueryRow(ctx, `
		SELECT `+boardChannelColumns+`
		  FROM board_channels c
		 WHERE c.project_id = $1::uuid
		   AND (c.name = $2 OR ($3 AND c.id = $2::uuid))`,
		projectID, ref, looksLikeUUID(ref))
	c, err := scanBoardChannel(row.Scan)
	return c, noRows(err)
}

// ListBoardChannels lists a project's channels with, for the principal given, the newest
// sequence number in each, where that principal has read to, and how many posts lie between.
func (s *Store) ListBoardChannels(ctx context.Context, projectID, principalID domain.ID, archived bool) ([]domain.BoardChannel, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT `+boardChannelColumns+`,
		       COALESCE((SELECT max(p.seq) FROM board_posts p WHERE p.channel_id = c.id), 0),
		       COALESCE((SELECT k.last_seq FROM board_cursors k
		                  WHERE k.channel_id = c.id AND k.principal_id = $2::uuid), 0)
		  FROM board_channels c
		 WHERE c.project_id = $1::uuid
		   AND ($3 OR c.archived_at IS NULL)
		 ORDER BY c.name`, projectID, nullable(principalID), archived)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.BoardChannel{}
	var ids []domain.ID
	for rows.Next() {
		var c domain.BoardChannel
		if err := rows.Scan(&c.ID, &c.ProjectID, &c.Name, &c.Topic, &c.CreatedBy, &c.CreatedAt,
			&c.ArchivedAt, &c.LastSeq, &c.Cursor); err != nil {
			return nil, err
		}
		out = append(out, c)
		ids = append(ids, c.ID)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return out, nil
	}
	// Unread counts: live posts past the cursor, per channel, in one round trip.
	cursors := make([]int64, len(out))
	for i := range out {
		cursors[i] = out[i].Cursor
	}
	crows, err := s.pool.Query(ctx, `
		SELECT c.id::text, count(p.id)
		  FROM unnest($1::uuid[], $2::bigint[]) AS c(id, cursor)
		  LEFT JOIN board_posts p ON p.channel_id = c.id AND p.seq > c.cursor AND p.deleted_at IS NULL
		 GROUP BY c.id`, ids, cursors)
	if err != nil {
		return nil, err
	}
	defer crows.Close()
	unread := map[domain.ID]int64{}
	for crows.Next() {
		var id domain.ID
		var n int64
		if err := crows.Scan(&id, &n); err != nil {
			return nil, err
		}
		unread[id] = n
	}
	if err := crows.Err(); err != nil {
		return nil, err
	}
	for i := range out {
		out[i].Unread = unread[out[i].ID]
	}
	return out, nil
}

// ArchiveBoardChannel hides a channel from the default listing; its posts stay readable.
func (s *Store) ArchiveBoardChannel(ctx context.Context, projectID, channelID domain.ID) error {
	tag, err := s.pool.Exec(ctx, `
		UPDATE board_channels SET archived_at = now()
		 WHERE project_id = $1::uuid AND id = $2::uuid AND archived_at IS NULL`, projectID, channelID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return domain.ErrNotFound
	}
	return nil
}

type CreateBoardPostParams struct {
	ProjectID domain.ID
	ChannelID domain.ID
	ThreadID  domain.ID // root post answered, or ""
	Author    domain.ID
	SessionID domain.ID
	TaskID    domain.ID
	Kind      domain.BoardPostKind
	Body      string
	Mentions  []string
	ClientKey string
}

// CreateBoardPost appends one post, numbering it under the project lock so sequence order is
// commit order, and writes the board.posted event in the same transaction.
//
// A repeated ClientKey from the same author returns the post it first created, so a client
// that retries a POST after a lost response does not say the same thing twice.
func (s *Store) CreateBoardPost(ctx context.Context, p CreateBoardPostParams) (domain.BoardPost, error) {
	if p.Mentions == nil {
		p.Mentions = []string{}
	}
	var out domain.BoardPost
	err := s.Tx(ctx, func(tx pgx.Tx) error {
		if p.ClientKey != "" {
			row := tx.QueryRow(ctx, `SELECT `+boardPostColumns+boardPostFrom+`
				 WHERE p.project_id = $1::uuid AND p.author = $2::uuid AND p.client_key = $3`,
				p.ProjectID, p.Author, p.ClientKey)
			existing, err := scanBoardPost(row.Scan)
			if err == nil {
				out = existing
				return nil
			}
			if err != pgx.ErrNoRows {
				return err
			}
		}
		if err := lockProject(ctx, tx, p.ProjectID); err != nil {
			return err
		}
		if p.ThreadID != "" {
			// A reply lives in its root's channel, and a reply to a reply joins the root's thread.
			var rootChannel, rootThread string
			var rootDeleted *bool
			if err := tx.QueryRow(ctx, `
				SELECT channel_id::text, COALESCE(thread_id::text, ''), deleted_at IS NOT NULL
				  FROM board_posts WHERE id = $1::uuid AND project_id = $2::uuid`,
				p.ThreadID, p.ProjectID).Scan(&rootChannel, &rootThread, &rootDeleted); err != nil {
				if err == pgx.ErrNoRows {
					return fmt.Errorf("%w: the post being answered does not exist", domain.ErrInvalidArgument)
				}
				return err
			}
			if rootThread != "" {
				p.ThreadID = rootThread
			}
			p.ChannelID = rootChannel
		}
		var seq int64
		var orgID domain.ID
		if err := tx.QueryRow(ctx, `
			UPDATE projects SET board_seq = board_seq + 1
			 WHERE id = $1::uuid
			RETURNING board_seq, organization_id::text`, p.ProjectID).Scan(&seq, &orgID); err != nil {
			return noRows(err)
		}
		row := tx.QueryRow(ctx, `
			WITH inserted AS (
			    INSERT INTO board_posts (project_id, channel_id, seq, thread_id, author, session_id,
			                             task_id, kind, body, mentions, client_key)
			    VALUES ($1::uuid, $2::uuid, $3, $4::uuid, $5::uuid, $6::uuid, $7::uuid, $8, $9, $10, $11)
			    RETURNING *
			)
			SELECT `+boardPostColumns+` FROM inserted p `+boardPostJoins,
			p.ProjectID, p.ChannelID, seq, nullable(p.ThreadID), p.Author, nullable(p.SessionID),
			nullable(p.TaskID), string(p.Kind), p.Body, p.Mentions, p.ClientKey)
		post, err := scanBoardPost(row.Scan)
		if err != nil {
			if strings.Contains(err.Error(), "board_posts_channel_id_fkey") {
				return fmt.Errorf("%w: no such channel", domain.ErrNotFound)
			}
			return err
		}
		payload := map[string]any{
			"channel": post.Channel, "channel_id": post.ChannelID, "seq": post.Seq,
			"post_id": post.ID, "kind": string(post.Kind), "mentions": post.Mentions,
		}
		if post.ThreadID != "" {
			payload["thread_id"] = post.ThreadID
		}
		if post.TaskID != "" {
			payload["task_id"] = post.TaskID
			payload["task_ref"] = post.TaskRef
		}
		if post.SessionID != "" {
			payload["session_id"] = post.SessionID
		}
		if err := appendEvents(ctx, tx, orgID, p.ProjectID, p.Author, eventSpec{
			aggregateType: "board_channel", aggregateID: post.ChannelID, eventType: "board.posted",
			visibility: domain.VisibilityTeamSummary, payload: payload,
		}); err != nil {
			return err
		}
		out = post
		return nil
	})
	return out, err
}

// BoardPostFilter narrows ListBoardPosts. Zero values mean "no constraint".
type BoardPostFilter struct {
	ProjectID domain.ID
	ChannelID domain.ID
	ThreadID  domain.ID
	TaskID    domain.ID
	Author    domain.ID
	Mention   string // a handle, without the @
	Kinds     []domain.BoardPostKind
	Since     int64 // posts with seq > Since, oldest first (the resume cursor)
	Before    int64 // posts with seq < Before, newest first (paging back through history)
	RootsOnly bool  // leave out replies
	Limit     int
}

// ListBoardPosts reads posts in sequence order: with Since, everything newer than the cursor
// (oldest first); otherwise the newest Limit posts (also oldest first, so a page reads top to
// bottom), optionally those before a sequence number. Deleted posts keep their place with an
// empty body, so a cursor never has to account for gaps.
func (s *Store) ListBoardPosts(ctx context.Context, f BoardPostFilter) ([]domain.BoardPost, error) {
	where := []string{"p.project_id = $1::uuid"}
	args := []any{f.ProjectID}
	arg := func(v any) string {
		args = append(args, v)
		return fmt.Sprintf("$%d", len(args))
	}
	if f.ChannelID != "" {
		where = append(where, "p.channel_id = "+arg(f.ChannelID)+"::uuid")
	}
	if f.ThreadID != "" {
		a := arg(f.ThreadID)
		where = append(where, "(p.thread_id = "+a+"::uuid OR p.id = "+a+"::uuid)")
	}
	if f.TaskID != "" {
		where = append(where, "p.task_id = "+arg(f.TaskID)+"::uuid")
	}
	if f.Author != "" {
		where = append(where, "p.author = "+arg(f.Author)+"::uuid")
	}
	if f.Mention != "" {
		where = append(where, arg(f.Mention)+" = ANY(p.mentions)")
	}
	if len(f.Kinds) > 0 {
		kinds := make([]string, 0, len(f.Kinds))
		for _, k := range f.Kinds {
			kinds = append(kinds, string(k))
		}
		where = append(where, "p.kind = ANY("+arg(kinds)+"::text[])")
	}
	if f.Since > 0 {
		where = append(where, "p.seq > "+arg(f.Since))
	}
	if f.Before > 0 {
		where = append(where, "p.seq < "+arg(f.Before))
	}
	if f.RootsOnly {
		where = append(where, "p.thread_id IS NULL")
	}
	// Oldest first when resuming from a cursor; otherwise the newest page, which a reader
	// opening the board for the first time expects, returned in reading order below.
	order := "p.seq ASC"
	tail := f.Since == 0
	if tail {
		order = "p.seq DESC"
	}
	limit := f.Limit
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	rows, err := s.pool.Query(ctx, `
		SELECT `+boardPostColumns+boardPostFrom+`
		 WHERE `+strings.Join(where, " AND ")+`
		 ORDER BY `+order+`
		 LIMIT `+arg(limit), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.BoardPost{}
	for rows.Next() {
		p, err := scanBoardPost(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if tail {
		for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
			out[i], out[j] = out[j], out[i]
		}
	}
	return out, nil
}

// GetBoardPost loads one post of a project.
func (s *Store) GetBoardPost(ctx context.Context, projectID, id domain.ID) (domain.BoardPost, error) {
	row := s.pool.QueryRow(ctx, `SELECT `+boardPostColumns+boardPostFrom+`
		 WHERE p.project_id = $1::uuid AND p.id = $2::uuid`, projectID, id)
	p, err := scanBoardPost(row.Scan)
	return p, noRows(err)
}

// DeleteBoardPost retracts a post. The row stays so sequence numbers and threads hold; its
// body is no longer returned.
func (s *Store) DeleteBoardPost(ctx context.Context, projectID, id domain.ID) error {
	tag, err := s.pool.Exec(ctx, `
		UPDATE board_posts SET deleted_at = now(), body = '-'
		 WHERE project_id = $1::uuid AND id = $2::uuid AND deleted_at IS NULL`, projectID, id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return domain.ErrNotFound
	}
	return nil
}

// AckBoard records that a principal has read a channel up to seq. Cursors only move forward.
func (s *Store) AckBoard(ctx context.Context, projectID, principalID, channelID domain.ID, seq int64) (int64, error) {
	var last int64
	err := s.pool.QueryRow(ctx, `
		INSERT INTO board_cursors (project_id, principal_id, channel_id, last_seq)
		VALUES ($1::uuid, $2::uuid, $3::uuid, $4)
		ON CONFLICT (principal_id, channel_id) DO UPDATE
		   SET last_seq = GREATEST(board_cursors.last_seq, EXCLUDED.last_seq), updated_at = now()
		RETURNING last_seq`, projectID, principalID, channelID, seq).Scan(&last)
	return last, err
}

// BoardSeq is the project's newest sequence number: what a reader catching up has to reach.
func (s *Store) BoardSeq(ctx context.Context, projectID domain.ID) (int64, error) {
	var seq int64
	err := s.pool.QueryRow(ctx, `SELECT board_seq FROM projects WHERE id = $1::uuid`, projectID).Scan(&seq)
	return seq, noRows(err)
}
