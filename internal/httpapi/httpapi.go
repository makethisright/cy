// Package httpapi is how the handlers of the daemon's API, those of the core
// and of plugins, read requests and answer them.
package httpapi

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/makethisright/cradle/internal/api"
	"github.com/makethisright/cradle/internal/core"
)

// Error is an error with a status other than 400.
type Error struct {
	Code int
	Err  error
}

func (e Error) Error() string { return e.Err.Error() }

// JSON answers with what fn returns.
func JSON(fn func(*http.Request) (any, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		v, err := fn(r)
		Reply(w, v, err)
	}
}

// Reply answers with v, or with err if it isn't nil.
func Reply(w http.ResponseWriter, v any, err error) {
	w.Header().Set("Content-Type", "application/json")
	if err != nil {
		code := http.StatusBadRequest
		var e Error
		switch {
		case errors.As(err, &e):
			code = e.Code
		case errors.Is(err, core.ErrNotApplied):
			code = http.StatusInternalServerError
		}
		w.WriteHeader(code)
		v = api.Error{Error: err.Error()}
	} else if v == nil {
		v = struct{}{}
	}
	json.NewEncoder(w).Encode(v)
}

// Decode reads a request's body.
func Decode[T any](r io.Reader) (T, error) {
	var v T
	return v, json.NewDecoder(r).Decode(&v)
}
