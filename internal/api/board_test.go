package api

import (
	"net/http"
	"strings"
	"testing"

	"github.com/aburan28/conductor/internal/coord"
	"github.com/aburan28/conductor/internal/domain"
)

// The board over HTTP (docs/BOARD.md): who may read and post, where a post lands by default,
// what a resume cursor returns, and that a post about a private task stays inside the circle
// that may see the task.

func (h *harness) boardPost(t *testing.T, token string, body map[string]any) (int, domain.BoardPost) {
	t.Helper()
	var post domain.BoardPost
	code := h.jsonDo(token, http.MethodPost, h.projectPath("/board/posts"), body, &post)
	return code, post
}

func (h *harness) boardRead(t *testing.T, token, query string) coord.ReadResult {
	t.Helper()
	var out coord.ReadResult
	if code := h.jsonDo(token, http.MethodGet, h.projectPath("/board/posts"+query), nil, &out); code != http.StatusOK {
		t.Fatalf("read board%s = %d", query, code)
	}
	return out
}

func TestBoardPostsLandInGeneralAndReadersResumeBySeq(t *testing.T) {
	h := newHarness(t)

	code, first := h.boardPost(t, h.bobTok, map[string]any{
		"body": "Starting on the router; @alice I will need dir:internal/router for an hour.",
		"kind": "status"})
	if code != http.StatusCreated {
		t.Fatalf("post = %d", code)
	}
	if first.Channel != "general" || first.Seq != 1 || first.Handle != "bob" ||
		len(first.Mentions) != 1 || first.Mentions[0] != "alice" {
		t.Fatalf("first post = %+v", first)
	}
	// A retry with the same client key is the same post.
	if code, again := h.boardPost(t, h.bobTok, map[string]any{"body": "once", "client_key": "k1"}); code != http.StatusCreated || again.Seq != 2 {
		t.Fatalf("keyed post = %d %+v", code, again)
	}
	if code, again := h.boardPost(t, h.bobTok, map[string]any{"body": "once", "client_key": "k1"}); code != http.StatusCreated || again.Seq != 2 {
		t.Fatalf("retried keyed post = %d %+v", code, again)
	}
	// Bad input.
	if code, _ := h.boardPost(t, h.bobTok, map[string]any{"body": "   "}); code != http.StatusBadRequest {
		t.Errorf("empty body = %d, want 400", code)
	}
	if code, _ := h.boardPost(t, h.bobTok, map[string]any{"body": "x", "kind": "rant"}); code != http.StatusBadRequest {
		t.Errorf("unknown kind = %d, want 400", code)
	}
	if code, _ := h.boardPost(t, h.bobTok, map[string]any{"body": "x", "channel": "nope"}); code != http.StatusNotFound {
		t.Errorf("unknown channel = %d, want 404", code)
	}
	// A long body is clamped, not refused.
	if code, long := h.boardPost(t, h.bobTok, map[string]any{"body": strings.Repeat("a", 5000)}); code != http.StatusCreated || len([]rune(long.Body)) != 2000 {
		t.Errorf("long body = %d, %d runes", code, len([]rune(long.Body)))
	}

	// A reply follows its root and reads back as one thread.
	code, reply := h.boardPost(t, h.aliceTok, map[string]any{
		"body": "Fine, I am in internal/api only.", "kind": "answer", "thread_id": first.ID})
	if code != http.StatusCreated || reply.ThreadID != first.ID || reply.Channel != "general" {
		t.Fatalf("reply = %d %+v", code, reply)
	}
	thread := h.boardRead(t, h.bobTok, "?thread="+first.ID)
	if len(thread.Posts) != 2 || thread.Posts[0].Replies != 1 {
		t.Fatalf("thread = %+v", thread.Posts)
	}

	// Resume: everything after seq 2, and the cursor advances on ack.
	page := h.boardRead(t, h.aliceTok, "?channel=general&since=2&ack=1")
	if len(page.Posts) != 2 || page.NextSince != 4 || page.Latest != 4 || page.Cursor != 4 {
		t.Fatalf("since=2 → %d posts next %d latest %d cursor %d", len(page.Posts), page.NextSince, page.Latest, page.Cursor)
	}
	mine := h.boardRead(t, h.aliceTok, "?mention=me")
	if len(mine.Posts) != 1 || mine.Posts[0].ID != first.ID {
		t.Fatalf("mention=me → %+v", mine.Posts)
	}
	byKind := h.boardRead(t, h.aliceTok, "?kind=status,answer")
	if len(byKind.Posts) != 2 {
		t.Fatalf("kind filter → %d", len(byKind.Posts))
	}

	// Channels carry the reader's position.
	var channels struct {
		Channels []domain.BoardChannel `json:"channels"`
	}
	if code := h.jsonDo(h.aliceTok, http.MethodGet, h.projectPath("/board/channels"), nil, &channels); code != http.StatusOK {
		t.Fatal(code)
	}
	if len(channels.Channels) != 1 || channels.Channels[0].Unread != 0 || channels.Channels[0].LastSeq != 4 {
		t.Fatalf("channels for alice = %+v", channels.Channels)
	}
	if code := h.jsonDo(h.bobTok, http.MethodGet, h.projectPath("/board/channels"), nil, &channels); code != http.StatusOK {
		t.Fatal(code)
	}
	if channels.Channels[0].Unread != 4 {
		t.Errorf("bob never acked and sees %d unread, want 4", channels.Channels[0].Unread)
	}

	if n := h.countEvents(t, "board.posted"); n != 4 {
		t.Errorf("%d board.posted events, want 4", n)
	}
}

func TestBoardRolesAndPrivateTasks(t *testing.T) {
	h := newHarness(t)
	_, observerTok := h.member("olive", domain.RoleObserver)
	_, maintainerTok := h.member("mia", domain.RoleMaintainer)

	// Observers read, never post; outsiders see nothing.
	if code, _ := h.boardPost(t, observerTok, map[string]any{"body": "hi"}); code != http.StatusForbidden {
		t.Errorf("observer post = %d, want 403", code)
	}
	if code, _ := h.do(h.outTok, http.MethodGet, h.projectPath("/board/posts"), nil); code != http.StatusNotFound {
		t.Errorf("outsider read = %d, want 404", code)
	}
	if code, _ := h.do("", http.MethodGet, h.projectPath("/board/posts"), nil); code != http.StatusUnauthorized {
		t.Errorf("anonymous read = %d, want 401", code)
	}

	// Channels: anyone who can post opens one; archiving takes maintainer.
	var ch domain.BoardChannel
	if code := h.jsonDo(h.bobTok, http.MethodPost, h.projectPath("/board/channels"),
		map[string]any{"name": "Blockers", "topic": "what is stuck"}, &ch); code != http.StatusCreated || ch.Name != "blockers" {
		t.Fatalf("create channel = %d %+v", code, ch)
	}
	if code, _ := h.do(h.bobTok, http.MethodPost, h.projectPath("/board/channels"), map[string]any{"name": "blockers"}); code != http.StatusConflict {
		t.Errorf("duplicate channel = %d, want 409", code)
	}
	if code, _ := h.do(h.bobTok, http.MethodPost, h.projectPath("/board/channels"), map[string]any{"name": "No Good"}); code != http.StatusBadRequest {
		t.Errorf("bad channel name = %d, want 400", code)
	}
	if code, _ := h.do(h.bobTok, http.MethodPost, h.projectPath("/board/channels/blockers/archive"), nil); code != http.StatusForbidden {
		t.Errorf("contributor archive = %d, want 403", code)
	}

	// Alice files a private task and posts about it; bob must not learn it exists.
	var private struct {
		ID  domain.ID `json:"id"`
		Ref string    `json:"ref"`
	}
	if code := h.jsonDo(h.aliceTok, http.MethodPost, h.projectPath("/tasks"),
		map[string]any{"title": "Rotate the signing key", "status": "ready", "visibility": "private"}, &private); code != http.StatusCreated {
		t.Fatalf("private task = %d", code)
	}
	code, secret := h.boardPost(t, h.aliceTok, map[string]any{"body": "key rotation in progress", "task": private.Ref, "channel": "blockers"})
	if code != http.StatusCreated || secret.TaskRef != private.Ref {
		t.Fatalf("post on private task = %d %+v", code, secret)
	}
	if code, _ := h.boardPost(t, h.bobTok, map[string]any{"body": "what is this?", "task": private.Ref}); code != http.StatusNotFound {
		t.Errorf("bob posting about alice's private task = %d, want 404", code)
	}
	code, open := h.boardPost(t, h.bobTok, map[string]any{"body": "an open note", "channel": "blockers"})
	if code != http.StatusCreated {
		t.Fatal(code)
	}

	for who, tok := range map[string]string{"alice": h.aliceTok, "maintainer": maintainerTok} {
		got := h.boardRead(t, tok, "?channel=blockers")
		if len(got.Posts) != 2 {
			t.Errorf("%s sees %d posts in #blockers, want 2", who, len(got.Posts))
		}
	}
	for who, tok := range map[string]string{"bob": h.bobTok, "observer": observerTok} {
		got := h.boardRead(t, tok, "?channel=blockers")
		if len(got.Posts) != 1 || got.Posts[0].ID != open.ID {
			t.Errorf("%s sees %+v in #blockers; the private task's post must be absent", who, got.Posts)
		}
		for _, p := range got.Posts {
			if strings.Contains(p.Body, "rotation") || p.TaskRef == private.Ref {
				t.Errorf("%s learned about the private task: %+v", who, p)
			}
		}
	}

	// Retraction: not bob's post, so bob is refused; a maintainer may.
	if code, _ := h.do(h.bobTok, http.MethodDelete, h.projectPath("/board/posts/"+secret.ID), nil); code != http.StatusForbidden {
		t.Errorf("bob retracting alice's post = %d, want 403", code)
	}
	if code, _ := h.do(maintainerTok, http.MethodDelete, h.projectPath("/board/posts/"+open.ID), nil); code != http.StatusOK {
		t.Errorf("maintainer retract = %d", code)
	}
	if code, _ := h.do(h.aliceTok, http.MethodDelete, h.projectPath("/board/posts/not-a-post"), nil); code != http.StatusNotFound {
		t.Errorf("retract nonsense id = %d, want 404", code)
	}
	after := h.boardRead(t, h.bobTok, "?channel=blockers")
	if len(after.Posts) != 1 || after.Posts[0].Body != "" || after.Posts[0].DeletedAt == nil {
		t.Errorf("retracted post reads back as %+v", after.Posts)
	}

	// Maintainers archive; the archived channel refuses new posts and leaves the list.
	if code, _ := h.do(maintainerTok, http.MethodPost, h.projectPath("/board/channels/blockers/archive"), nil); code != http.StatusOK {
		t.Errorf("maintainer archive failed")
	}
	if code, _ := h.boardPost(t, h.bobTok, map[string]any{"body": "late", "channel": "blockers"}); code != http.StatusConflict {
		t.Errorf("post to archived channel = %d, want 409", code)
	}
	var ack struct {
		Cursor int64 `json:"cursor"`
	}
	if code := h.jsonDo(h.bobTok, http.MethodPost, h.projectPath("/board/ack"), map[string]any{"channel": "blockers", "seq": 2}, &ack); code != http.StatusOK || ack.Cursor != 2 {
		t.Errorf("ack = %d %+v", code, ack)
	}
}
