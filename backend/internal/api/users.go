package api

import (
	"encoding/json"
	"net/http"
	"strings"

	"github.com/tidemarq/tidemarq/internal/auth"
	"github.com/tidemarq/tidemarq/internal/db"
)

type createUserRequest struct {
	Username string `json:"username"`
	Password string `json:"password"`
	Role     string `json:"role"`
}

type updateUserRequest struct {
	Username string `json:"username"`
	Password string `json:"password"`
	Role     string `json:"role"`
}

var validRoles = map[string]bool{
	"admin":    true,
	"operator": true,
	"viewer":   true,
}

func (s *Server) handleListUsers(w http.ResponseWriter, r *http.Request) {
	users, err := s.db.ListUsers(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to list users", "internal_error")
		return
	}
	if users == nil {
		users = []*db.User{}
	}
	writeJSON(w, http.StatusOK, users)
}

func (s *Server) handleCreateUser(w http.ResponseWriter, r *http.Request) {
	var req createUserRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body", "bad_request")
		return
	}

	if req.Username == "" || req.Password == "" {
		writeError(w, http.StatusBadRequest, "username and password are required", "bad_request")
		return
	}
	if len(req.Password) < 8 {
		writeError(w, http.StatusBadRequest, "password must be at least 8 characters", "bad_request")
		return
	}
	if !validRoles[req.Role] {
		writeError(w, http.StatusBadRequest, "role must be admin, operator, or viewer", "bad_request")
		return
	}

	hash, err := auth.HashPassword(req.Password)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to hash password", "internal_error")
		return
	}

	user, err := s.db.CreateUser(r.Context(), req.Username, hash, req.Role, false)
	if err != nil {
		if err == db.ErrConflict {
			writeError(w, http.StatusConflict, "username already exists", "conflict")
			return
		}
		writeError(w, http.StatusInternalServerError, "failed to create user", "internal_error")
		return
	}

	if s.auditSvc != nil {
		s.auditSvc.LogAuth(r.Context(), actorFromRequest(r), "user_created",
			"Created user "+user.Username, "role="+user.Role)
	}
	writeJSON(w, http.StatusCreated, user)
}

func (s *Server) handleGetUser(w http.ResponseWriter, r *http.Request) {
	id, err := parseIDParam(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid user id", "bad_request")
		return
	}

	user, err := s.db.GetUserByID(r.Context(), id)
	if err != nil {
		if err == db.ErrNotFound {
			writeError(w, http.StatusNotFound, "user not found", "not_found")
			return
		}
		writeError(w, http.StatusInternalServerError, "failed to get user", "internal_error")
		return
	}

	writeJSON(w, http.StatusOK, user)
}

func (s *Server) handleUpdateUser(w http.ResponseWriter, r *http.Request) {
	id, err := parseIDParam(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid user id", "bad_request")
		return
	}

	var req updateUserRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body", "bad_request")
		return
	}

	if req.Role != "" && !validRoles[req.Role] {
		writeError(w, http.StatusBadRequest, "role must be admin, operator, or viewer", "bad_request")
		return
	}

	params := db.UpdateUserParams{}
	if req.Username != "" {
		params.Username = &req.Username
	}
	if req.Password != "" {
		if len(req.Password) < 8 {
			writeError(w, http.StatusBadRequest, "password must be at least 8 characters", "bad_request")
			return
		}
		hash, err := auth.HashPassword(req.Password)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "failed to hash password", "internal_error")
			return
		}
		params.PasswordHash = &hash
	}
	if req.Role != "" {
		params.Role = &req.Role
	}

	user, err := s.db.UpdateUser(r.Context(), id, params)
	if err != nil {
		switch err {
		case db.ErrNotFound:
			writeError(w, http.StatusNotFound, "user not found", "not_found")
		case db.ErrConflict:
			writeError(w, http.StatusConflict, "username already exists", "conflict")
		default:
			writeError(w, http.StatusInternalServerError, "failed to update user", "internal_error")
		}
		return
	}

	if s.auditSvc != nil {
		s.auditSvc.LogAuth(r.Context(), actorFromRequest(r), "user_updated",
			"Updated user "+user.Username, userUpdateDetail(params))
	}
	writeJSON(w, http.StatusOK, user)
}

func (s *Server) handleDeleteUser(w http.ResponseWriter, r *http.Request) {
	id, err := parseIDParam(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid user id", "bad_request")
		return
	}

	// Prevent an admin from deleting their own account — doing so could lock
	// everyone out if they are the last admin.
	if claims := auth.ClaimsFromContext(r.Context()); claims != nil && claims.UserID == id {
		writeError(w, http.StatusBadRequest, "cannot delete your own account", "bad_request")
		return
	}

	// Resolve the username before deletion so the audit entry can carry it.
	var target string
	if u, err := s.db.GetUserByID(r.Context(), id); err == nil {
		target = u.Username
	}

	if err := s.db.DeleteUser(r.Context(), id); err != nil {
		if err == db.ErrNotFound {
			writeError(w, http.StatusNotFound, "user not found", "not_found")
			return
		}
		writeError(w, http.StatusInternalServerError, "failed to delete user", "internal_error")
		return
	}

	if s.auditSvc != nil {
		s.auditSvc.LogAuth(r.Context(), actorFromRequest(r), "user_deleted",
			"Deleted user "+target, "")
	}
	w.WriteHeader(http.StatusNoContent)
}

// actorFromRequest returns the authenticated username carried in the request
// claims, or "unknown" if none are present (should not happen for authed
// routes but keeps logs non-empty rather than crashing).
func actorFromRequest(r *http.Request) string {
	if c := auth.ClaimsFromContext(r.Context()); c != nil {
		return c.Username
	}
	return "unknown"
}

// userUpdateDetail returns a compact description of which fields a user
// update touched, so the audit log distinguishes a password reset from a
// role change without having to diff the row.
func userUpdateDetail(p db.UpdateUserParams) string {
	parts := make([]string, 0, 3)
	if p.Username != nil {
		parts = append(parts, "username")
	}
	if p.PasswordHash != nil {
		parts = append(parts, "password")
	}
	if p.Role != nil {
		parts = append(parts, "role")
	}
	if len(parts) == 0 {
		return ""
	}
	return "fields=" + strings.Join(parts, ",")
}

