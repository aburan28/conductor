package api

import (
	"net/http"
	"strconv"
	"strings"

	"github.com/aburan28/conductor/internal/coord"
	"github.com/aburan28/conductor/internal/domain"
)

// The board (docs/BOARD.md): project channels of short, deliberate posts that sessions and
// people address to each other, read by sequence number so an agent can resume where it
// stopped. Every route is under the project so a project-scoped token can use it; reading
// takes observer, posting contributor or runner, archiving a channel maintainer.

func (s *Server) boardRoutes(m *http.ServeMux) {
	auth := s.authenticate
	m.HandleFunc("GET /v1/projects/{project}/board/channels", auth(s.listBoardChannels))
	m.HandleFunc("POST /v1/projects/{project}/board/channels", auth(s.createBoardChannel))
	m.HandleFunc("POST /v1/projects/{project}/board/channels/{channel}/archive", auth(s.archiveBoardChannel))
	m.HandleFunc("GET /v1/projects/{project}/board/posts", auth(s.listBoardPosts))
	m.HandleFunc("POST /v1/projects/{project}/board/posts", auth(s.createBoardPost))
	m.HandleFunc("DELETE /v1/projects/{project}/board/posts/{post}", auth(s.deleteBoardPost))
	m.HandleFunc("POST /v1/projects/{project}/board/ack", auth(s.ackBoard))
}

func (s *Server) listBoardChannels(w http.ResponseWriter, r *http.Request, p domain.Principal) {
	project, caller, err := s.project(r, p, domain.RoleObserver)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	archived := r.URL.Query().Get("archived") == "1" || r.URL.Query().Get("archived") == "true"
	channels, err := s.svc.Channels(r.Context(), caller, project.ID, archived)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	s.ok(w, r, http.StatusOK, map[string]any{"channels": channels})
}

type createBoardChannelBody struct {
	Name  string `json:"name"`
	Topic string `json:"topic"`
}

func (s *Server) createBoardChannel(w http.ResponseWriter, r *http.Request, p domain.Principal) {
	project, caller, err := s.project(r, p, domain.RoleObserver)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	var body createBoardChannelBody
	if err := decode(r, &body); err != nil {
		s.fail(w, r, err)
		return
	}
	channel, err := s.svc.CreateChannel(r.Context(), caller, project.ID, body.Name, body.Topic)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	s.ok(w, r, http.StatusCreated, channel)
}

func (s *Server) archiveBoardChannel(w http.ResponseWriter, r *http.Request, p domain.Principal) {
	project, caller, err := s.project(r, p, domain.RoleObserver)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if err := s.svc.ArchiveChannel(r.Context(), caller, project.ID, r.PathValue("channel")); err != nil {
		s.fail(w, r, err)
		return
	}
	s.ok(w, r, http.StatusOK, map[string]any{"archived": true})
}

func int64Param(r *http.Request, name string) int64 {
	if v := r.URL.Query().Get(name); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil {
			return n
		}
	}
	return 0
}

func (s *Server) listBoardPosts(w http.ResponseWriter, r *http.Request, p domain.Principal) {
	project, caller, err := s.project(r, p, domain.RoleObserver)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	q := r.URL.Query()
	params := coord.ReadParams{
		Channel: q.Get("channel"), Task: q.Get("task"), ThreadID: q.Get("thread"),
		Mention: q.Get("mention"), Author: q.Get("author"),
		Since: int64Param(r, "since"), Before: int64Param(r, "before"),
		RootsOnly: q.Get("roots") == "1", Limit: intParam(r, "limit", 100),
		Ack: q.Get("ack") == "1",
	}
	for _, k := range q["kind"] {
		for _, part := range strings.Split(k, ",") {
			if part = strings.TrimSpace(part); part != "" {
				params.Kinds = append(params.Kinds, domain.BoardPostKind(part))
			}
		}
	}
	out, err := s.svc.Read(r.Context(), caller, project.ID, params)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	s.ok(w, r, http.StatusOK, out)
}

type createBoardPostBody struct {
	Channel   string               `json:"channel"`
	Body      string               `json:"body"`
	Kind      domain.BoardPostKind `json:"kind"`
	Task      string               `json:"task"`
	ThreadID  domain.ID            `json:"thread_id"`
	ClientKey string               `json:"client_key"`
}

func (s *Server) createBoardPost(w http.ResponseWriter, r *http.Request, p domain.Principal) {
	project, caller, err := s.project(r, p, domain.RoleObserver)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	var body createBoardPostBody
	if err := decode(r, &body); err != nil {
		s.fail(w, r, err)
		return
	}
	if s.idempotent(w, r, p) {
		return
	}
	post, err := s.svc.Post(r.Context(), caller, project.ID, coord.PostParams{
		Channel: body.Channel, Body: body.Body, Kind: body.Kind, Task: body.Task,
		ThreadID: body.ThreadID, ClientKey: body.ClientKey,
	})
	if err != nil {
		s.fail(w, r, err)
		return
	}
	s.remember(r, p, http.StatusCreated, post)
	s.ok(w, r, http.StatusCreated, post)
}

func (s *Server) deleteBoardPost(w http.ResponseWriter, r *http.Request, p domain.Principal) {
	project, caller, err := s.project(r, p, domain.RoleObserver)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if err := s.svc.Retract(r.Context(), caller, project.ID, r.PathValue("post")); err != nil {
		if isBadUUID(err) {
			err = domain.ErrNotFound
		}
		s.fail(w, r, err)
		return
	}
	s.ok(w, r, http.StatusOK, map[string]any{"retracted": true})
}

type ackBoardBody struct {
	Channel string `json:"channel"`
	Seq     int64  `json:"seq"`
}

func (s *Server) ackBoard(w http.ResponseWriter, r *http.Request, p domain.Principal) {
	project, caller, err := s.project(r, p, domain.RoleObserver)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	var body ackBoardBody
	if err := decode(r, &body); err != nil {
		s.fail(w, r, err)
		return
	}
	cursor, err := s.svc.Ack(r.Context(), caller, project.ID, body.Channel, body.Seq)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	s.ok(w, r, http.StatusOK, map[string]any{"cursor": cursor})
}
