package coord

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/aburan28/conductor/internal/db"
	"github.com/aburan28/conductor/internal/domain"
	"github.com/aburan28/conductor/internal/privacy"
)

// The board (docs/BOARD.md): the one place a principal can address free text to the rest of
// the project, on purpose, in bounded pieces, and read what every other session has chosen to
// say about its work.
//
// Three rules hold it inside the privacy boundary of DESIGN.md §12 and §24.4:
//   - a post is written by an explicit call (a person typing, an agent calling
//     coord_board_post), never captured from a stream, a terminal, or a model's output;
//   - the body is clamped to privacy.MaxBoardBody, and nothing but the body is text;
//   - a post that names a task is shown only to those who may see that task.

// mentionPattern finds @handles in a body. Handles are the principal handles of this control
// plane; a trailing '.' or ',' belongs to the sentence, not the handle.
var mentionPattern = regexp.MustCompile(`(^|[^A-Za-z0-9_])@([A-Za-z0-9][A-Za-z0-9_.-]*)`)

// Mentions lists the distinct handles a body names with @, in order of first appearance.
func Mentions(body string) []string {
	seen := map[string]bool{}
	out := []string{}
	for _, m := range mentionPattern.FindAllStringSubmatch(body, -1) {
		h := strings.TrimRight(m[2], ".-_")
		if h == "" || seen[h] {
			continue
		}
		seen[h] = true
		out = append(out, h)
	}
	return out
}

// PostParams is what a caller says when it posts.
type PostParams struct {
	Channel   string // name or id; "" means the default channel
	Body      string
	Kind      domain.BoardPostKind
	Task      string // task ref or id, or ""
	ThreadID  domain.ID
	ClientKey string
}

// Post appends a post to the board. Posting is executing work's privilege: contributors and
// runners can; observers and reviewers read.
func (s *Service) Post(ctx context.Context, c Caller, projectID domain.ID, p PostParams) (domain.BoardPost, error) {
	if !c.CanExecute() {
		return domain.BoardPost{}, fmt.Errorf("%w: role %s cannot post to the board", domain.ErrNotPermitted, c.Role)
	}
	body := strings.TrimSpace(p.Body)
	if body == "" {
		return domain.BoardPost{}, fmt.Errorf("%w: a post needs a body", domain.ErrInvalidArgument)
	}
	body = privacy.ClampBoardBody(body)
	if p.Kind == "" {
		p.Kind = domain.BoardNote
	}
	if err := domain.Validate(p.Kind, domain.AllBoardPostKinds, "kind"); err != nil {
		return domain.BoardPost{}, err
	}
	if len(p.ClientKey) > 128 {
		return domain.BoardPost{}, fmt.Errorf("%w: client_key is at most 128 characters", domain.ErrInvalidArgument)
	}

	params := db.CreateBoardPostParams{
		ProjectID: projectID, ThreadID: p.ThreadID, Author: c.Principal.ID, SessionID: c.SessionID,
		Kind: p.Kind, Body: body, Mentions: Mentions(body), ClientKey: p.ClientKey,
	}
	if p.Task != "" {
		task, err := resolveTask(ctx, s.Store, projectID, p.Task)
		if err != nil {
			if errors.Is(err, domain.ErrNotFound) {
				return domain.BoardPost{}, fmt.Errorf("%w: task %q", domain.ErrNotFound, p.Task)
			}
			return domain.BoardPost{}, err
		}
		// Naming a task you could not see would confirm it exists (§12.3).
		if task.Visibility == domain.VisibilityPrivate && task.CreatedBy != c.Principal.ID &&
			!c.Role.Can(domain.RoleMaintainer) {
			return domain.BoardPost{}, fmt.Errorf("%w: task %q", domain.ErrNotFound, p.Task)
		}
		params.TaskID = task.ID
	}
	if p.ThreadID == "" {
		name := strings.ToLower(strings.TrimSpace(p.Channel))
		if name == "" {
			name = db.DefaultBoardChannel
		}
		channel, err := s.Store.GetBoardChannel(ctx, projectID, name)
		if errors.Is(err, domain.ErrNotFound) && name == db.DefaultBoardChannel {
			channel, err = s.Store.EnsureBoardChannel(ctx, projectID, name,
				"Everything that has no better place", c.Principal.ID)
		}
		if err != nil {
			if errors.Is(err, domain.ErrNotFound) {
				return domain.BoardPost{}, fmt.Errorf("%w: channel %q (conductor board channels lists them)", domain.ErrNotFound, name)
			}
			return domain.BoardPost{}, err
		}
		if channel.ArchivedAt != nil {
			return domain.BoardPost{}, fmt.Errorf("%w: channel %q is archived", domain.ErrIllegalTransition, channel.Name)
		}
		params.ChannelID = channel.ID
	} else if !looksLikeUUID(p.ThreadID) {
		return domain.BoardPost{}, fmt.Errorf("%w: thread must be a post id", domain.ErrInvalidArgument)
	}
	return s.Store.CreateBoardPost(ctx, params)
}

// ReadParams narrows a read of the board.
type ReadParams struct {
	Channel   string // name or id; "" means every channel
	Task      string // ref or id
	ThreadID  domain.ID
	Mention   string // handle; "me" is the caller
	Author    string // handle, or "me"
	Kinds     []domain.BoardPostKind
	Since     int64
	Before    int64
	RootsOnly bool
	Limit     int
	// Ack moves the caller's cursor on the channel read to the newest sequence returned.
	// It needs a single channel; with none named it is ignored.
	Ack bool
}

// ReadResult is a page of posts with what the reader needs to come back for the rest.
type ReadResult struct {
	Posts []domain.BoardPost `json:"posts"`
	// NextSince is the sequence number to pass as `since` next time; it is the newest seq in
	// this page, or the caller's `since` when the page is empty.
	NextSince int64 `json:"next_since"`
	// Latest is the project's newest sequence number; Latest > NextSince means more follows.
	Latest int64 `json:"latest"`
	// Cursor is where the caller has acknowledged reading to on the channel, when one is named.
	Cursor int64 `json:"cursor,omitempty"`
}

// Read lists posts the caller may see.
func (s *Service) Read(ctx context.Context, c Caller, projectID domain.ID, p ReadParams) (ReadResult, error) {
	f := db.BoardPostFilter{ProjectID: projectID, ThreadID: p.ThreadID, Kinds: p.Kinds,
		Since: p.Since, Before: p.Before, RootsOnly: p.RootsOnly, Limit: p.Limit}
	var channel domain.BoardChannel
	if p.Channel != "" {
		var err error
		channel, err = s.Store.GetBoardChannel(ctx, projectID, strings.ToLower(strings.TrimSpace(p.Channel)))
		if err != nil {
			return ReadResult{}, err
		}
		f.ChannelID = channel.ID
	}
	if p.Task != "" {
		task, err := resolveTask(ctx, s.Store, projectID, p.Task)
		if err != nil {
			return ReadResult{}, err
		}
		f.TaskID = task.ID
	}
	for _, k := range p.Kinds {
		if err := domain.Validate(k, domain.AllBoardPostKinds, "kind"); err != nil {
			return ReadResult{}, err
		}
	}
	if p.Mention != "" {
		f.Mention = p.Mention
		if p.Mention == "me" {
			f.Mention = c.Principal.Handle
		}
	}
	if p.Author != "" {
		if p.Author == "me" {
			f.Author = c.Principal.ID
		} else {
			who, err := s.Store.GetPrincipalByHandle(ctx, c.Principal.OrganizationID, p.Author)
			if err != nil {
				return ReadResult{}, err
			}
			f.Author = who.ID
		}
	}
	posts, err := s.Store.ListBoardPosts(ctx, f)
	if err != nil {
		return ReadResult{}, err
	}
	posts, err = s.visiblePosts(ctx, c, projectID, posts)
	if err != nil {
		return ReadResult{}, err
	}
	out := ReadResult{Posts: posts, NextSince: p.Since}
	for _, post := range posts {
		if post.Seq > out.NextSince {
			out.NextSince = post.Seq
		}
	}
	if out.Latest, err = s.Store.BoardSeq(ctx, projectID); err != nil {
		return ReadResult{}, err
	}
	if channel.ID != "" {
		out.Cursor = channel.Cursor
		if p.Ack && out.NextSince > 0 {
			if out.Cursor, err = s.Store.AckBoard(ctx, projectID, c.Principal.ID, channel.ID, out.NextSince); err != nil {
				return ReadResult{}, err
			}
		}
	}
	return out, nil
}

// visiblePosts drops posts about tasks the caller may not see. The caller's own posts always
// stay: a principal can read back what it published.
func (s *Service) visiblePosts(ctx context.Context, c Caller, projectID domain.ID, posts []domain.BoardPost) ([]domain.BoardPost, error) {
	var ids []domain.ID
	for _, p := range posts {
		if p.TaskID != "" {
			ids = append(ids, p.TaskID)
		}
	}
	if len(ids) == 0 {
		return posts, nil
	}
	tasks, err := s.Store.TaskAccessFor(ctx, projectID, ids, nil)
	if err != nil {
		return nil, err
	}
	out := make([]domain.BoardPost, 0, len(posts))
	for _, p := range posts {
		if p.TaskID != "" && p.Author != c.Principal.ID {
			if t, ok := tasks[p.TaskID]; ok && t.Visibility == domain.VisibilityPrivate &&
				t.CreatedBy != c.Principal.ID && !c.Role.Can(domain.RoleMaintainer) {
				continue
			}
		}
		out = append(out, p)
	}
	return out, nil
}

// Channels lists the board's channels with the caller's read position in each.
func (s *Service) Channels(ctx context.Context, c Caller, projectID domain.ID, archived bool) ([]domain.BoardChannel, error) {
	channels, err := s.Store.ListBoardChannels(ctx, projectID, c.Principal.ID, archived)
	if err != nil {
		return nil, err
	}
	sort.SliceStable(channels, func(i, j int) bool {
		// The default channel first, then by name.
		if (channels[i].Name == db.DefaultBoardChannel) != (channels[j].Name == db.DefaultBoardChannel) {
			return channels[i].Name == db.DefaultBoardChannel
		}
		return channels[i].Name < channels[j].Name
	})
	return channels, nil
}

// CreateChannel opens a channel. Anyone who can post can open one; a channel is a shared
// heading, not territory.
func (s *Service) CreateChannel(ctx context.Context, c Caller, projectID domain.ID, name, topic string) (domain.BoardChannel, error) {
	if !c.CanExecute() {
		return domain.BoardChannel{}, fmt.Errorf("%w: role %s cannot open a channel", domain.ErrNotPermitted, c.Role)
	}
	name = strings.ToLower(strings.TrimSpace(name))
	if name == "" {
		return domain.BoardChannel{}, fmt.Errorf("%w: a channel needs a name", domain.ErrInvalidArgument)
	}
	topic = strings.TrimSpace(topic)
	if r := []rune(topic); len(r) > privacy.MaxBoardTopic {
		topic = string(r[:privacy.MaxBoardTopic]) + "…"
	}
	if _, err := s.Store.GetBoardChannel(ctx, projectID, name); err == nil {
		return domain.BoardChannel{}, fmt.Errorf("%w: channel %q already exists", domain.ErrDuplicate, name)
	} else if !errors.Is(err, domain.ErrNotFound) {
		return domain.BoardChannel{}, err
	}
	channel, err := s.Store.EnsureBoardChannel(ctx, projectID, name, topic, c.Principal.ID)
	if err != nil {
		return domain.BoardChannel{}, err
	}
	project, err := s.Store.GetProject(ctx, projectID)
	if err != nil {
		return domain.BoardChannel{}, err
	}
	err = s.Store.AppendEvent(ctx, project.OrganizationID, projectID, c.Principal.ID,
		"board_channel", channel.ID, "board.channel_created", domain.VisibilityTeamSummary,
		map[string]any{"channel": channel.Name, "channel_id": channel.ID})
	return channel, err
}

// ArchiveChannel closes a channel to new posts. Maintainers only: it changes what the whole
// team sees by default.
func (s *Service) ArchiveChannel(ctx context.Context, c Caller, projectID domain.ID, ref string) error {
	if !c.Role.Can(domain.RoleMaintainer) {
		return fmt.Errorf("%w: archiving a channel takes maintainer", domain.ErrNotPermitted)
	}
	channel, err := s.Store.GetBoardChannel(ctx, projectID, strings.ToLower(strings.TrimSpace(ref)))
	if err != nil {
		return err
	}
	if channel.Name == db.DefaultBoardChannel {
		return fmt.Errorf("%w: the %s channel cannot be archived", domain.ErrIllegalTransition, db.DefaultBoardChannel)
	}
	return s.Store.ArchiveBoardChannel(ctx, projectID, channel.ID)
}

// Retract removes a post's body. The author may retract their own post; a maintainer any.
func (s *Service) Retract(ctx context.Context, c Caller, projectID, postID domain.ID) error {
	post, err := s.Store.GetBoardPost(ctx, projectID, postID)
	if err != nil {
		return err
	}
	if post.Author != c.Principal.ID && !c.Role.Can(domain.RoleMaintainer) {
		return fmt.Errorf("%w: only the author or a maintainer can retract a post", domain.ErrNotPermitted)
	}
	return s.Store.DeleteBoardPost(ctx, projectID, postID)
}

// Ack records that the caller has read a channel through seq.
func (s *Service) Ack(ctx context.Context, c Caller, projectID domain.ID, channel string, seq int64) (int64, error) {
	ch, err := s.Store.GetBoardChannel(ctx, projectID, strings.ToLower(strings.TrimSpace(channel)))
	if err != nil {
		return 0, err
	}
	if seq < 0 {
		return 0, fmt.Errorf("%w: seq must not be negative", domain.ErrInvalidArgument)
	}
	return s.Store.AckBoard(ctx, projectID, c.Principal.ID, ch.ID, seq)
}

// looksLikeUUID is the loose check the store uses, repeated here so an obviously wrong
// thread id is refused with a clear message instead of a cast error.
func looksLikeUUID(s string) bool {
	return len(s) == 36 && strings.Count(s, "-") == 4
}
