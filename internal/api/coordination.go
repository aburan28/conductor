package api

import (
	"net/http"
	"strconv"

	"github.com/aburan28/conductor/internal/domain"
)

// Coordination channels (DESIGN.md §11.7): the conversation between two efforts that
// overlap, which Conductor opens instead of refusing one of them.
//
// Read access is a contributor's, not a maintainer's. The whole point is that the agent
// which just discovered it is working someone else's territory can read what they have
// already tried and say what it is about to change, in the same breath as the check that
// found the overlap. A channel it cannot reach is a channel it will not use.
//
// These routes sit under /v1/projects/{project}/coordination rather than reusing the word
// "channel" at the top level, because a notification channel (internal/notify) is a
// different thing that ships events outward.

func (s *Server) coordinationRoutes(m *http.ServeMux) {
	auth := s.authenticate
	m.HandleFunc("GET /v1/projects/{project}/coordination", auth(s.listCoordination))
	m.HandleFunc("GET /v1/projects/{project}/coordination/{channel}", auth(s.getCoordination))
	m.HandleFunc("POST /v1/projects/{project}/coordination/{channel}/messages", auth(s.postCoordination))
	m.HandleFunc("POST /v1/projects/{project}/coordination/{channel}/close", auth(s.closeCoordination))
}

type coordinationList struct {
	Channels []domain.CoordinationChannel `json:"channels"`
}

func (s *Server) listCoordination(w http.ResponseWriter, r *http.Request, p domain.Principal) {
	project, caller, err := s.project(r, p, domain.RoleObserver)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	// ?task= narrows to the channels one task is party to, which is what an agent asking
	// "what am I in?" means. Without it the view is the project's directory of overlaps.
	if task := r.URL.Query().Get("task"); task != "" {
		channels, err := s.svc.Store.CoordinationForTask(
			r.Context(), domain.ID(task), caller.Principal.ID)
		if err != nil {
			s.fail(w, r, err)
			return
		}
		s.ok(w, r, http.StatusOK, coordinationList{Channels: channels})
		return
	}
	includeClosed := r.URL.Query().Get("all") == "true"
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	channels, err := s.svc.Store.ListCoordination(
		r.Context(), project.ID, caller.Principal.ID, includeClosed, limit)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	s.ok(w, r, http.StatusOK, coordinationList{Channels: channels})
}

func (s *Server) getCoordination(w http.ResponseWriter, r *http.Request, p domain.Principal) {
	project, caller, err := s.project(r, p, domain.RoleObserver)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	ch, err := s.svc.Store.GetCoordination(
		r.Context(), project.ID, r.PathValue("channel"), caller.Principal.ID)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	s.ok(w, r, http.StatusOK, ch)
}

type postCoordinationBody struct {
	Kind   string    `json:"kind"`
	Body   string    `json:"body"`
	TaskID domain.ID `json:"task_id"`
}

func (s *Server) postCoordination(w http.ResponseWriter, r *http.Request, p domain.Principal) {
	project, caller, err := s.project(r, p, domain.RoleContributor)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	var body postCoordinationBody
	if err := decode(r, &body); err != nil {
		s.fail(w, r, err)
		return
	}
	msg, err := s.svc.PostCoordination(r.Context(), caller, project.ID,
		r.PathValue("channel"), domain.CoordinationMessageKind(body.Kind), body.Body, body.TaskID)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	s.ok(w, r, http.StatusCreated, msg)
}

type closeCoordinationBody struct {
	// State is "settled" (the members agreed how to divide the work) or "closed" (the
	// overlap is over). Settled is the usual one: it records that the conversation reached
	// an answer, and the room stays readable.
	State string `json:"state"`
	Note  string `json:"note"`
}

func (s *Server) closeCoordination(w http.ResponseWriter, r *http.Request, p domain.Principal) {
	project, caller, err := s.project(r, p, domain.RoleContributor)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	var body closeCoordinationBody
	if err := decode(r, &body); err != nil {
		s.fail(w, r, err)
		return
	}
	state := domain.CoordinationState(body.State)
	if state == "" {
		state = domain.CoordinationSettled
	}
	existing, err := s.svc.Store.GetCoordination(
		r.Context(), project.ID, r.PathValue("channel"), caller.Principal.ID)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	ch, err := s.svc.Store.CloseCoordination(r.Context(), project.ID, existing.ID, state, body.Note)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	s.svc.AnnounceCoordinationClosed(r.Context(), project, ch, caller.Principal)
	s.ok(w, r, http.StatusOK, ch)
}
