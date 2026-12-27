package mcp

import (
	"net/http"
	"strings"
	"testing"

	"github.com/aburan28/conductor/internal/domain"
)

// coord_board_post defaults the task to the one being worked on, and coord_board_read passes
// the resume cursor through; coord_get_work mentions unread channels (docs/BOARD.md).

func TestBoardToolsTalkToTheBoardAPI(t *testing.T) {
	stub := newStubPlane(t, map[string]func(w http.ResponseWriter, r *http.Request){
		"/v1/projects/demo/board/posts": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if r.Method == http.MethodPost {
				_, _ = w.Write([]byte(`{"id":"p1","seq":3,"channel":"general","kind":"status","body":"on it"}`))
				return
			}
			if r.URL.Query().Get("since") != "2" || r.URL.Query().Get("ack") != "1" || r.URL.Query().Get("channel") != "general" {
				t.Errorf("read query = %s", r.URL.RawQuery)
			}
			_, _ = w.Write([]byte(`{"posts":[{"seq":3,"body":"on it"}],"next_since":3,"latest":3}`))
		},
		"/v1/projects/demo/board/channels": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"channels":[{"name":"general","unread":2,"cursor":5,"last_seq":7},{"name":"quiet","unread":0}]}`))
		},
	})
	s := newTestServer(stub.URL)
	s.fence = domain.Fence{TaskID: "T-7"}

	text, isErr := call(t, s, "coord_board_post", map[string]any{"body": "on it", "kind": "status"})
	if isErr || !strings.Contains(text, `"seq": 3`) {
		t.Fatalf("post → %v %q", isErr, text)
	}
	var posted *recorded
	for i := range stub.requests {
		if stub.requests[i].Method == http.MethodPost && strings.HasSuffix(stub.requests[i].Path, "/board/posts") {
			posted = &stub.requests[i]
		}
	}
	if posted == nil || posted.Body["task"] != "T-7" || posted.Body["body"] != "on it" {
		t.Fatalf("post request = %+v; want the active task attached", posted)
	}
	if _, isErr := call(t, s, "coord_board_post", map[string]any{"body": "  "}); !isErr {
		t.Error("an empty body was accepted")
	}

	text, isErr = call(t, s, "coord_board_read", map[string]any{"channel": "general", "since": 2, "ack": true})
	if isErr || !strings.Contains(text, `"next_since": 3`) {
		t.Fatalf("read → %v %q", isErr, text)
	}
	text, isErr = call(t, s, "coord_board_read", map[string]any{"channels": true})
	if isErr || !strings.Contains(text, `"quiet"`) {
		t.Fatalf("channels → %v %q", isErr, text)
	}

	digest := s.boardDigest(t.Context())
	if !strings.Contains(digest, "#general: 2 unread") || strings.Contains(digest, "quiet") {
		t.Errorf("digest = %q", digest)
	}
}
