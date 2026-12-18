package daemon

import (
	"context"
	"encoding/json"
	"net/http"

	"github.com/andrianbdn/oddk/internal/operations"
)

func (s *Server) handlePITR(w http.ResponseWriter, r *http.Request) {
	op := &operations.PITROp{Deps: s.opDeps, Instance: r.PathValue("name"), Action: r.PathValue("action")}
	if op.Action == "enable-with-interval" || r.ContentLength != 0 {
		if op.Action == "enable-with-interval" {
			op.Action = "enable"
		}
		var request struct {
			ArchiveInterval string `json:"archiveInterval"`
		}
		if op.Action != "enable" || json.NewDecoder(r.Body).Decode(&request) != nil || request.ArchiveInterval == "" {
			s.writeError(w, http.StatusBadRequest, "expected archiveInterval for PITR enable")
			return
		}
		op.ArchiveInterval = request.ArchiveInterval
	}
	s.clearWriteDeadline(w, op.Name())
	if err := s.executor.Execute(context.Background(), op); err != nil {
		s.writeOpError(w, err)
		return
	}
	s.handlePITRStatus(w, r)
}

func (s *Server) handlePITRStatus(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if _, err := s.store.Instances.Get(name); err != nil {
		s.writeOpError(w, err)
		return
	}
	st, err := operations.DetailedPITRStatus(s.opDeps, name)
	if err != nil {
		s.writeOpError(w, err)
		return
	}
	s.writeJSON(w, http.StatusOK, map[string]any{"instance": name, "enabled": st != nil, "status": st})
}
