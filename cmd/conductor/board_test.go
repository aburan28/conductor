package main

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/aburan28/conductor/internal/client"
)

func TestBoardListAndPost(t *testing.T) {
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		seen = append(seen, r.Method+" "+r.URL.RequestURI()+" "+string(body))
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPost {
			io.WriteString(w, `{"id":"p3","channel":"general","seq":3}`)
			return
		}
		io.WriteString(w, `{"posts":[{"id":"p1","channel":"general","seq":1,"handle":"rachel","kind":"question",
			"task_ref":"T-42","body":"two\nlines\u001b[2J"},{"id":"p2","channel":"general","seq":2,"thread_id":"p1",
			"handle":"adam","kind":"answer","body":"yes"}],"next_since":2,"latest":5}`)
	}))
	defer srv.Close()
	board := newBoardTarget(client.New(srv.URL, "t"), "demo")

	var out bytes.Buffer
	if err := runBoardList(context.Background(), board, boardQuery{Channel: "general", Mention: "@me"}, false, &out); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"#general  1  @rachel  question  T-42", "    two\n    lines[2J\n",
		"↳ #general  2  @adam  answer", "next: conductor board general --mention @me --since 2"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("list output lacks %q:\n%s", want, out.String())
		}
	}

	out.Reset()
	if err := runBoardPost(context.Background(), board, boardDraft{Body: "hi", ThreadID: "p1"}, false, &out); err != nil {
		t.Fatal(err)
	}
	if out.String() != "posted #general 3 p3\n" {
		t.Errorf("post output: %q", out.String())
	}
	want := []string{
		"GET /v1/projects/demo/board/posts?channel=general&mention=me ",
		`POST /v1/projects/demo/board/posts {"body":"hi","thread_id":"p1"}`,
	}
	if strings.Join(seen, "\n") != strings.Join(want, "\n") {
		t.Errorf("requests:\n%s", strings.Join(seen, "\n"))
	}
}

// Watching starts at the newest post, resumes from what it has seen, and ends with its context.
func TestBoardWatch(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var queries []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		queries = append(queries, r.URL.RawQuery)
		w.Header().Set("Content-Type", "application/json")
		switch len(queries) {
		case 1:
			io.WriteString(w, `{"posts":[],"next_since":0,"latest":7}`)
		case 2:
			io.WriteString(w, `{"posts":[{"channel":"general","seq":8,"body":"new"}],"next_since":8,"latest":8}`)
		default:
			cancel()
			io.WriteString(w, `{"posts":[],"next_since":8,"latest":8}`)
		}
	}))
	defer srv.Close()
	var out bytes.Buffer
	err := runBoardWatch(ctx, newBoardTarget(client.New(srv.URL, "t"), "demo"), boardQuery{}, true,
		time.Millisecond, false, &out)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(out.String(), "new") != 1 || strings.Join(queries, " ") != "limit=1 since=7 since=8" {
		t.Errorf("queries %q, output:\n%s", queries, out.String())
	}
}
