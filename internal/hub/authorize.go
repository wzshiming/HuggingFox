package hub

import (
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"net/http"

	"github.com/matrixhub-ai/hfd/pkg/authenticate"
)

// Operation names what an Authorize call admits.
type Operation string

const (
	OperationListRepos  Operation = "list_repos"
	OperationReadRepo   Operation = "read_repo"
	OperationUpdateRepo Operation = "update_repo"
)

func (o Operation) String() string { return string(o) }

// IsUpdate reports whether the operation may change a repository.
func (o Operation) IsUpdate() bool { return o == OperationUpdateRepo }

// Context narrows an operation: Author scopes a listing, Ref names the revision read or updated.
type Context struct {
	Author string
	Ref    string
}

// AuthorizeFunc admits op on name, a repository name or, for listings, a repository type.
// Errors wrapping fs.ErrPermission answer 403, authenticate.ErrUnauthenticated 401, anything else 500; nil allows.
type AuthorizeFunc func(ctx context.Context, op Operation, name string, c Context) error

func (f AuthorizeFunc) check(ctx context.Context, op Operation, name string, c Context) error {
	if f == nil {
		return nil
	}
	return f(ctx, op, name, c)
}

func (h *Handler) allow(w http.ResponseWriter, r *http.Request, op Operation, name string, c Context) bool {
	err := h.opts.Authorize.check(r.Context(), op, name, c)
	if err == nil {
		return true
	}
	respondAuthorizeError(w, r, op, name, err)
	return false
}

func respondAuthorizeError(w http.ResponseWriter, r *http.Request, op Operation, name string, err error) {
	switch {
	case errors.Is(err, fs.ErrPermission):
		respond(w, "permission denied", http.StatusForbidden)
	case errors.Is(err, authenticate.ErrUnauthenticated):
		respond(w, "Unauthorized", http.StatusUnauthorized)
	default:
		slog.ErrorContext(r.Context(), "authorize error", "op", op, "repo", name, "error", err)
		respond(w, err.Error(), http.StatusInternalServerError)
	}
}
