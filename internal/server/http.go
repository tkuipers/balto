package server

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"

	m "balto/internal/machine"
)

// Requests of the worker protocol. The worker token is sent only to connect;
// every other call carries the session that connecting returned.
type (
	ConnectRequest struct {
		Protocol int       `json:"protocol"`
		Models   []m.Model `json:"models"`
		Can      []Can     `json:"can"`
	}
	ConnectReply struct {
		Session string `json:"session"`
	}
	ClaimRequest struct {
		Session string `json:"session"`
		Free    int    `json:"free"`
	}
	ClaimReply struct {
		Jobs []Job `json:"jobs"`
	}
	HeartbeatRequest struct {
		Session string  `json:"session"`
		Running []int64 `json:"running"`
		Free    int     `json:"free"`
	}
	HeartbeatReply struct {
		Stop []int64 `json:"stop"`
	}
	ToolRequest struct {
		Session string          `json:"session"`
		Token   string          `json:"token"`
		CallID  string          `json:"call_id"`
		Tool    string          `json:"tool"`
		Args    json.RawMessage `json:"args"`
	}
	ReportRequest struct {
		Session string      `json:"session"`
		State   WorkerState `json:"state"`
	}
	DoingRequest struct {
		Session string `json:"session"`
		Token   string `json:"token"`
		Kind    string `json:"kind,omitempty"`
		Text    string `json:"text"`
	}
)

// Requests and replies of the operator's commands.
type (
	NameRequest struct{ Name string }
	TokenReply  struct{ Token string }
	IDReply     struct{ ID int64 }
	OpenReply   struct{ Opened bool }
	TalkRequest struct {
		Project string
		Text    string
		Spec    *Spec
		Version int
	}
	VersionReply struct{ Version int }
	NeedsReply   struct{ Needs []Need }
	TreeReply    struct{ Pieces []TreeLine }
	RunRequest   struct {
		Run    int64
		Action string
	}
	AllowRequest struct {
		Run  int64
		More int
	}
	PieceRequest struct {
		Piece    int64
		Guidance string
	}
	AttemptRequest struct{ Attempt int64 }
	TextReply      struct{ Text string }
	Empty          struct{}
)

// ErrorReply is the body of every refused request.
type ErrorReply struct {
	Error *Error `json:"error"`
}

const maxBody = 10 << 20

func handle[Q, R any](mux *http.ServeMux, path string, fn func(r *http.Request, q Q) (R, error)) {
	mux.HandleFunc("POST "+path, func(w http.ResponseWriter, r *http.Request) {
		var q Q
		d := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody))
		d.DisallowUnknownFields()
		if err := d.Decode(&q); err != nil {
			reply(w, http.StatusBadRequest, ErrorReply{refuse("bad_request", "cannot read this request: %v", err)})
			return
		}
		out, err := fn(r, q)
		var e *Error
		switch {
		case errors.As(err, &e):
			reply(w, http.StatusConflict, ErrorReply{e})
		case err != nil:
			// Any failure here is the server's own, so the caller may try again.
			if r.Context().Err() == nil {
				slog.Error("request failed", "path", path, "error", err)
			}
			reply(w, http.StatusServiceUnavailable, ErrorReply{refuse("server_error", "the server could not do this now")})
		default:
			reply(w, http.StatusOK, out)
		}
	})
}

func reply(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

// WorkerHandler serves the worker protocol.
func (s *Server) WorkerHandler() http.Handler {
	mux := http.NewServeMux()
	handle(mux, "/worker/connect", func(r *http.Request, q ConnectRequest) (ConnectReply, error) {
		token, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		session, err := s.Connect(r.Context(), token, q.Protocol, q.Models, q.Can...)
		return ConnectReply{session}, err
	})
	handle(mux, "/worker/claim", func(r *http.Request, q ClaimRequest) (ClaimReply, error) {
		jobs, err := s.Claim(r.Context(), q.Session, q.Free)
		return ClaimReply{jobs}, err
	})
	handle(mux, "/worker/heartbeat", func(r *http.Request, q HeartbeatRequest) (HeartbeatReply, error) {
		stop, err := s.Heartbeat(r.Context(), q.Session, q.Running, q.Free)
		return HeartbeatReply{stop}, err
	})
	handle(mux, "/worker/tool", func(r *http.Request, q ToolRequest) (Answer, error) {
		return s.Tool(r.Context(), q.Session, q.Token, q.CallID, q.Tool, q.Args)
	})
	handle(mux, "/worker/ended", func(r *http.Request, q EndedRequest) (Empty, error) {
		return Empty{}, s.Ended(r.Context(), q)
	})
	handle(mux, "/worker/report", func(r *http.Request, q ReportRequest) (Empty, error) {
		return Empty{}, s.Report(r.Context(), q.Session, q.State)
	})
	handle(mux, "/worker/doing", func(r *http.Request, q DoingRequest) (Empty, error) {
		return Empty{}, s.Doing(r.Context(), q.Session, q.Token, q.Kind, q.Text)
	})
	mux.HandleFunc("POST /worker/files", s.serveFiles)
	return mux
}

// serveFiles sends an archive, which is why it cannot use handle. A failure halfway
// breaks the connection, so that the worker never mistakes part of it for the whole.
func (s *Server) serveFiles(w http.ResponseWriter, r *http.Request) {
	var q DoingRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody)).Decode(&q); err != nil {
		reply(w, http.StatusBadRequest, ErrorReply{refuse("bad_request", "cannot read this request: %v", err)})
		return
	}
	out := &started{ResponseWriter: w}
	err := s.Files(r.Context(), q.Session, q.Token, out)
	var e *Error
	switch {
	case err == nil:
	case out.yes:
		slog.Error("sending files failed", "error", err)
		panic(http.ErrAbortHandler)
	case errors.As(err, &e):
		reply(w, http.StatusConflict, ErrorReply{e})
	default:
		slog.Error("sending files failed", "error", err)
		reply(w, http.StatusServiceUnavailable, ErrorReply{refuse("server_error", "the server could not do this now")})
	}
}

// started remembers whether anything has been sent.
type started struct {
	http.ResponseWriter
	yes bool
}

func (s *started) Write(p []byte) (int, error) {
	s.yes = true
	return s.ResponseWriter.Write(p)
}

// OperatorHandler serves the user's commands. It has no login of its own, so it
// must only ever listen on a socket that nobody else can open.
func (s *Server) OperatorHandler() http.Handler {
	mux := http.NewServeMux()
	named := func(fn func(context.Context, string) error) func(*http.Request, NameRequest) (Empty, error) {
		return func(r *http.Request, q NameRequest) (Empty, error) { return Empty{}, fn(r.Context(), q.Name) }
	}
	handle(mux, "/op/usage", func(r *http.Request, _ Empty) (Usage, error) { return s.Usage(r.Context()) })
	handle(mux, "/op/run/allow", func(r *http.Request, q AllowRequest) (Empty, error) {
		return Empty{}, s.Allow(r.Context(), q.Run, q.More)
	})
	handle(mux, "/op/project/create", func(r *http.Request, q ProjectRequest) (IDReply, error) {
		id, err := s.AddProject(r.Context(), q)
		return IDReply{id}, err
	})
	handle(mux, "/op/project/budget", func(r *http.Request, q ProjectRequest) (Empty, error) {
		return Empty{}, s.SetBudget(r.Context(), q.Name, q.Budget)
	})
	handle(mux, "/op/project/trust", named(s.Trust))
	handle(mux, "/op/worker/add", func(r *http.Request, q NameRequest) (TokenReply, error) {
		t, err := s.AddWorker(r.Context(), q.Name)
		return TokenReply{t}, err
	})
	handle(mux, "/op/worker/revoke", named(s.RevokeWorker))
	handle(mux, "/op/plan/open", func(r *http.Request, q OpenRequest) (OpenReply, error) {
		opened, err := s.OpenConversation(r.Context(), q)
		return OpenReply{opened}, err
	})
	handle(mux, "/op/plan/show", func(r *http.Request, q NameRequest) (Conversation, error) { return s.Conversation(r.Context(), q.Name) })
	handle(mux, "/op/plan/say", func(r *http.Request, q TalkRequest) (Empty, error) {
		return Empty{}, s.Say(r.Context(), q.Project, q.Text)
	})
	handle(mux, "/op/plan/edit", func(r *http.Request, q TalkRequest) (VersionReply, error) {
		if q.Spec == nil {
			return VersionReply{}, refuse("bad_request", "there is no spec in this request")
		}
		v, err := s.EditSpec(r.Context(), q.Project, *q.Spec)
		return VersionReply{v}, err
	})
	handle(mux, "/op/plan/signoff", func(r *http.Request, q TalkRequest) (Empty, error) {
		return Empty{}, s.SignOff(r.Context(), q.Project, q.Version)
	})
	handle(mux, "/op/plan/abandon", named(s.Abandon))
	handle(mux, "/op/needs", func(r *http.Request, _ Empty) (NeedsReply, error) {
		n, err := s.Needs(r.Context())
		return NeedsReply{n}, err
	})
	handle(mux, "/op/run/set", func(r *http.Request, q RunRequest) (Empty, error) {
		return Empty{}, s.SetRun(r.Context(), q.Run, q.Action)
	})
	handle(mux, "/op/piece/retry", func(r *http.Request, q PieceRequest) (Empty, error) {
		return Empty{}, s.Retry(r.Context(), q.Piece, q.Guidance)
	})
	handle(mux, "/op/piece", func(r *http.Request, q PieceRequest) (PieceDetail, error) {
		return s.Piece(r.Context(), q.Piece)
	})
	handle(mux, "/op/solution", func(r *http.Request, q PieceRequest) (TextReply, error) {
		text, err := s.Solution(r.Context(), q.Piece)
		return TextReply{text}, err
	})
	handle(mux, "/op/overview", func(r *http.Request, _ Empty) (Overview, error) { return s.Overview(r.Context()) })
	handle(mux, "/op/desk", func(r *http.Request, q NameRequest) (DeskDetail, error) { return s.Desk(r.Context(), q.Name) })
	handle(mux, "/op/agent", func(r *http.Request, q AttemptRequest) (AgentLog, error) { return s.AgentLog(r.Context(), q.Attempt) })
	handle(mux, "/op/status", func(r *http.Request, _ Empty) (Status, error) { return s.Status(r.Context()) })
	handle(mux, "/op/tree", func(r *http.Request, q RunRequest) (TreeReply, error) {
		t, err := s.Tree(r.Context(), q.Run)
		return TreeReply{t}, err
	})
	return mux
}
