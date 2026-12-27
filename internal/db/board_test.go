package db

import (
	"strconv"
	"sync"
	"testing"

	"github.com/aburan28/conductor/internal/domain"
)

// The board at the store level (docs/BOARD.md): sequence numbers are commit order and
// gap-free, a retried post is one post, replies follow their root, cursors only advance.

func (f *fixture) post(t *testing.T, author domain.Principal, channel domain.ID, body string) domain.BoardPost {
	t.Helper()
	p, err := f.store.CreateBoardPost(f.ctx, CreateBoardPostParams{
		ProjectID: f.project.ID, ChannelID: channel, Author: author.ID,
		Kind: domain.BoardNote, Body: body,
	})
	if err != nil {
		t.Fatalf("CreateBoardPost: %v", err)
	}
	return p
}

func TestBoardPostsAreNumberedInCommitOrderWithoutGaps(t *testing.T) {
	f := newFixture(t)
	general, err := f.store.EnsureBoardChannel(f.ctx, f.project.ID, DefaultBoardChannel, "", f.alice.ID)
	if err != nil {
		t.Fatalf("EnsureBoardChannel: %v", err)
	}
	again, err := f.store.EnsureBoardChannel(f.ctx, f.project.ID, DefaultBoardChannel, "other topic", f.bob.ID)
	if err != nil || again.ID != general.ID {
		t.Fatalf("EnsureBoardChannel again = %+v, %v; want the same channel", again, err)
	}

	const n = 24
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			who := f.alice
			if i%2 == 1 {
				who = f.bob
			}
			f.post(t, who, general.ID, "post "+strconv.Itoa(i))
		}(i)
	}
	wg.Wait()

	posts, err := f.store.ListBoardPosts(f.ctx, BoardPostFilter{ProjectID: f.project.ID, ChannelID: general.ID})
	if err != nil {
		t.Fatalf("ListBoardPosts: %v", err)
	}
	if len(posts) != n {
		t.Fatalf("%d posts listed, want %d", len(posts), n)
	}
	for i, p := range posts {
		if p.Seq != int64(i+1) {
			t.Fatalf("post %d has seq %d; sequence numbers must be 1..n without gaps", i, p.Seq)
		}
		if p.Channel != DefaultBoardChannel || p.Handle == "" {
			t.Errorf("post lacks its channel name or author handle: %+v", p)
		}
	}
	seq, err := f.store.BoardSeq(f.ctx, f.project.ID)
	if err != nil || seq != n {
		t.Fatalf("BoardSeq = %d, %v; want %d", seq, err, n)
	}

	// Resume from the middle: only what is newer, oldest first.
	tail, err := f.store.ListBoardPosts(f.ctx, BoardPostFilter{ProjectID: f.project.ID, Since: 20})
	if err != nil || len(tail) != 4 || tail[0].Seq != 21 {
		t.Fatalf("Since=20 → %d posts (first seq %d), %v", len(tail), firstSeq(tail), err)
	}
	// Page back from the end: the newest two before 5, in reading order.
	back, err := f.store.ListBoardPosts(f.ctx, BoardPostFilter{ProjectID: f.project.ID, Before: 5, Limit: 2})
	if err != nil || len(back) != 2 || back[0].Seq != 3 || back[1].Seq != 4 {
		t.Fatalf("Before=5 → %v, %v", back, err)
	}
	// No cursor at all: the newest page, oldest first.
	newest, err := f.store.ListBoardPosts(f.ctx, BoardPostFilter{ProjectID: f.project.ID, Limit: 3})
	if err != nil || len(newest) != 3 || newest[0].Seq != 22 || newest[2].Seq != 24 {
		t.Fatalf("newest page → %v, %v", newest, err)
	}
}

func firstSeq(posts []domain.BoardPost) int64 {
	if len(posts) == 0 {
		return 0
	}
	return posts[0].Seq
}

func TestBoardRetriedPostIsOnePostAndRepliesFollowTheirRoot(t *testing.T) {
	f := newFixture(t)
	general, _ := f.store.EnsureBoardChannel(f.ctx, f.project.ID, DefaultBoardChannel, "", f.alice.ID)
	blockers, err := f.store.EnsureBoardChannel(f.ctx, f.project.ID, "blockers", "What is stuck", f.alice.ID)
	if err != nil {
		t.Fatalf("blockers: %v", err)
	}
	task := f.newTask(t, "Board test task")

	params := CreateBoardPostParams{
		ProjectID: f.project.ID, ChannelID: blockers.ID, Author: f.alice.ID, TaskID: task.ID,
		Kind: domain.BoardBlocker, Body: "migration lock held by T-9", Mentions: []string{"bob"},
		ClientKey: "retry-1",
	}
	first, err := f.store.CreateBoardPost(f.ctx, params)
	if err != nil {
		t.Fatalf("first: %v", err)
	}
	second, err := f.store.CreateBoardPost(f.ctx, params)
	if err != nil {
		t.Fatalf("second: %v", err)
	}
	if second.ID != first.ID || second.Seq != first.Seq {
		t.Fatalf("a retried post made a twin: %+v vs %+v", first, second)
	}
	if first.TaskRef != task.Ref || first.Kind != domain.BoardBlocker || len(first.Mentions) != 1 {
		t.Errorf("post lost its task, kind or mentions: %+v", first)
	}
	// Another author with the same key is a different post.
	params.Author = f.bob.ID
	if other, err := f.store.CreateBoardPost(f.ctx, params); err != nil || other.ID == first.ID {
		t.Fatalf("bob's post with alice's key: %+v, %v", other, err)
	}

	// A reply names the general channel but lands in the root's channel; a reply to the
	// reply joins the root's thread.
	reply, err := f.store.CreateBoardPost(f.ctx, CreateBoardPostParams{
		ProjectID: f.project.ID, ChannelID: general.ID, ThreadID: first.ID, Author: f.bob.ID,
		Kind: domain.BoardAnswer, Body: "released it",
	})
	if err != nil {
		t.Fatalf("reply: %v", err)
	}
	if reply.ChannelID != blockers.ID || reply.ThreadID != first.ID {
		t.Fatalf("reply did not follow its root: %+v", reply)
	}
	nested, err := f.store.CreateBoardPost(f.ctx, CreateBoardPostParams{
		ProjectID: f.project.ID, ThreadID: reply.ID, Author: f.alice.ID, Kind: domain.BoardNote, Body: "thanks",
	})
	if err != nil || nested.ThreadID != first.ID {
		t.Fatalf("nested reply: %+v, %v", nested, err)
	}
	thread, err := f.store.ListBoardPosts(f.ctx, BoardPostFilter{ProjectID: f.project.ID, ThreadID: first.ID})
	if err != nil || len(thread) != 3 {
		t.Fatalf("thread → %d posts, %v", len(thread), err)
	}
	if thread[0].Replies != 2 {
		t.Errorf("root reports %d replies, want 2", thread[0].Replies)
	}
	byMention, err := f.store.ListBoardPosts(f.ctx, BoardPostFilter{ProjectID: f.project.ID, Mention: "bob"})
	if err != nil || len(byMention) != 2 {
		t.Fatalf("mention bob → %d, %v", len(byMention), err)
	}
	byKind, err := f.store.ListBoardPosts(f.ctx, BoardPostFilter{ProjectID: f.project.ID,
		Kinds: []domain.BoardPostKind{domain.BoardAnswer}})
	if err != nil || len(byKind) != 1 || byKind[0].ID != reply.ID {
		t.Fatalf("kind answer → %v, %v", byKind, err)
	}
	byTask, err := f.store.ListBoardPosts(f.ctx, BoardPostFilter{ProjectID: f.project.ID, TaskID: task.ID})
	if err != nil || len(byTask) != 2 {
		t.Fatalf("task filter → %d, %v", len(byTask), err)
	}

	// Retraction keeps the row and its place, and drops the body.
	if err := f.store.DeleteBoardPost(f.ctx, f.project.ID, first.ID); err != nil {
		t.Fatalf("DeleteBoardPost: %v", err)
	}
	got, err := f.store.GetBoardPost(f.ctx, f.project.ID, first.ID)
	if err != nil || got.Body != "" || got.DeletedAt == nil || got.Seq != first.Seq {
		t.Fatalf("retracted post = %+v, %v", got, err)
	}
	if err := f.store.DeleteBoardPost(f.ctx, f.project.ID, first.ID); err != domain.ErrNotFound {
		t.Errorf("second retraction = %v, want not found", err)
	}

	// The event carries the position and shape, never the text.
	events, err := f.store.ListEvents(f.ctx, f.project.ID, 50)
	if err != nil {
		t.Fatal(err)
	}
	var posted int
	for _, e := range events {
		if e.Type != "board.posted" {
			continue
		}
		posted++
		if e.AggregateType != "board_channel" {
			t.Errorf("aggregate %q, want board_channel", e.AggregateType)
		}
		if _, ok := e.Payload["body"]; ok {
			t.Fatalf("board.posted carries the body: %v", e.Payload)
		}
		if e.Payload["seq"] == nil || e.Payload["channel"] == nil || e.Payload["post_id"] == nil {
			t.Errorf("board.posted lacks its pointer: %v", e.Payload)
		}
	}
	if posted != 4 {
		t.Errorf("%d board.posted events, want 4 (the retry made none)", posted)
	}
}

func TestBoardCursorsOnlyAdvanceAndCountUnread(t *testing.T) {
	f := newFixture(t)
	general, _ := f.store.EnsureBoardChannel(f.ctx, f.project.ID, DefaultBoardChannel, "", f.alice.ID)
	for i := 0; i < 5; i++ {
		f.post(t, f.alice, general.ID, "n "+strconv.Itoa(i))
	}
	if last, err := f.store.AckBoard(f.ctx, f.project.ID, f.bob.ID, general.ID, 3); err != nil || last != 3 {
		t.Fatalf("ack 3 → %d, %v", last, err)
	}
	if last, err := f.store.AckBoard(f.ctx, f.project.ID, f.bob.ID, general.ID, 2); err != nil || last != 3 {
		t.Fatalf("ack back to 2 → %d, %v; cursors must not move backwards", last, err)
	}
	channels, err := f.store.ListBoardChannels(f.ctx, f.project.ID, f.bob.ID, false)
	if err != nil || len(channels) != 1 {
		t.Fatalf("ListBoardChannels → %v, %v", channels, err)
	}
	c := channels[0]
	if c.LastSeq != 5 || c.Cursor != 3 || c.Unread != 2 {
		t.Fatalf("channel view = last %d cursor %d unread %d; want 5/3/2", c.LastSeq, c.Cursor, c.Unread)
	}
	// Alice never acked: everything is unread for her.
	mine, _ := f.store.ListBoardChannels(f.ctx, f.project.ID, f.alice.ID, false)
	if mine[0].Unread != 5 || mine[0].Cursor != 0 {
		t.Errorf("alice sees unread %d cursor %d; want 5/0", mine[0].Unread, mine[0].Cursor)
	}

	if err := f.store.ArchiveBoardChannel(f.ctx, f.project.ID, general.ID); err != nil {
		t.Fatal(err)
	}
	live, _ := f.store.ListBoardChannels(f.ctx, f.project.ID, f.bob.ID, false)
	all, _ := f.store.ListBoardChannels(f.ctx, f.project.ID, f.bob.ID, true)
	if len(live) != 0 || len(all) != 1 || all[0].ArchivedAt == nil {
		t.Errorf("archived channel: live %d, all %d", len(live), len(all))
	}
	if _, err := f.store.EnsureBoardChannel(f.ctx, f.project.ID, "Bad Name!", "", f.alice.ID); err == nil {
		t.Error("a channel name with spaces and punctuation was accepted")
	}
}
