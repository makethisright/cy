package proxy

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/makethisright/cradle/internal/api"
)

// requestsPath is the root domain's page for approving the access that boxes
// request (see docs/specs/access-requests.md), and <requestsPath>/<id> the
// one for a single request.
const requestsPath = ownPrefix + "requests"

// Access is the daemon's side of that page. The proxy only passes on the
// tokens of the browser that are for approving: the daemon checks them, and
// what they may see and change.
type Access interface {
	// Page returns what the page shows for request id, or without one for 0.
	Page(ctx context.Context, tokens []string, id int64) (api.AccessPage, error)
	// Decide approves or denies request id.
	Decide(ctx context.Context, tokens []string, id int64, approve bool) error
	// Revoke removes a route that an approved request added.
	Revoke(ctx context.Context, tokens []string, route api.Access) error
}

// ErrNoRequest is what Access returns for a request that doesn't exist, or
// that the tokens aren't for.
var ErrNoRequest = errors.New("no such request")

// RequestURL is the page for request id.
func RequestURL(domain string, id int64) string {
	return (&url.URL{Scheme: "https", Host: strings.ToLower(domain), Path: fmt.Sprintf("%s/%d", requestsPath, id)}).String()
}

// ApproverURL is a link that logs a browser in with tok, a token for
// approving, and goes on to the page.
func ApproverURL(domain, tok string) string {
	q := url.Values{"token": {tok}, "next": {requestsPath}}
	return (&url.URL{Scheme: "https", Host: strings.ToLower(domain), Path: loginPath, RawQuery: q.Encode()}).String()
}

func isRequestsPath(p string) bool {
	return p == requestsPath || strings.HasPrefix(p, requestsPath+"/")
}

// approves reports whether tok is a live token for approving. One from a
// remote peer isn't: its tenants are not ours.
func (s *Server) approves(tok string) bool {
	g, ok := s.grant(nil, tok)
	return ok && g.Approve && g.Peer == ""
}

// serveRequests is the page. A GET only shows it; a POST approves, denies or
// revokes, and must come from the page itself.
func (s *Server) serveRequests(w http.ResponseWriter, r *http.Request) {
	if s.Access == nil {
		http.NotFound(w, r)
		return
	}
	unknown := r.Header.Get("Sec-Fetch-Site") == "" && r.Header.Get("Origin") == ""
	if fromElsewhere(r) || r.Method == http.MethodPost && unknown {
		http.Error(w, "cross-origin request refused", http.StatusForbidden)
		return
	}
	var id int64
	if v, ok := strings.CutPrefix(r.URL.Path, requestsPath+"/"); ok {
		var err error
		if id, err = strconv.ParseInt(v, 10, 64); err != nil || id < 1 {
			http.NotFound(w, r)
			return
		}
	}
	var tokens []string
	for _, t := range rootTokens(r) {
		if s.approves(t) {
			tokens = append(tokens, t)
		}
	}
	switch {
	case len(tokens) == 0 && r.Method == http.MethodGet && wantsPage(r):
		s.toRoot(w, r, "", r.URL.Path)
	case len(tokens) == 0:
		http.Error(w, "unauthorized", http.StatusUnauthorized)
	case r.Method == http.MethodGet || r.Method == http.MethodHead:
		s.showRequests(w, r, tokens, id, nil)
	case r.Method == http.MethodPost:
		r.Body = http.MaxBytesReader(w, r.Body, 4<<10)
		if err := r.ParseForm(); err != nil {
			http.Error(w, "bad form", http.StatusBadRequest)
			return
		}
		if err := s.changeAccess(r, tokens); err != nil {
			s.showRequests(w, r, tokens, id, err)
			return
		}
		http.Redirect(w, r, r.URL.Path, http.StatusSeeOther)
	default:
		w.Header().Set("Allow", "GET, HEAD, POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (s *Server) changeAccess(r *http.Request, tokens []string) error {
	f := r.PostForm
	switch do := f.Get("do"); do {
	case "approve", "deny":
		which, err := strconv.ParseInt(f.Get("id"), 10, 64)
		if err != nil {
			return ErrNoRequest
		}
		return s.Access.Decide(r.Context(), tokens, which, do == "approve")
	case "revoke":
		return s.Access.Revoke(r.Context(), tokens, api.Access{Network: f.Get("network"), Service: f.Get("service"), Name: f.Get("name")})
	default:
		return fmt.Errorf("unknown action %q", do)
	}
}

// showRequests writes the page, with failed, if set, as why the last POST
// didn't work.
func (s *Server) showRequests(w http.ResponseWriter, r *http.Request, tokens []string, id int64, failed error) {
	p, err := s.Access.Page(r.Context(), tokens, id)
	switch {
	case errors.Is(err, ErrNoRequest):
		http.NotFound(w, r)
		return
	case err != nil:
		slog.Error("requests page", "err", err)
		http.Error(w, "the daemon doesn't answer", http.StatusBadGateway)
		return
	}
	code, msg := http.StatusOK, ""
	if failed != nil {
		code, msg = http.StatusConflict, failed.Error()
	}
	writePage(w, code, requestsPage, page{Action: r.URL.Path, Host: hostname(r.Host), Error: msg, Access: p})
}

// accessRequest is what the broker's "access" operation takes: what a call of
// Access does. Do is its action, "" for Page.
type accessRequest struct {
	Tokens []string   `json:"tokens"`
	Do     string     `json:"do,omitempty"`
	ID     int64      `json:"id,omitempty"`
	Route  api.Access `json:"route,omitzero"`
}

type accessAnswer struct {
	Error     string         `json:"error,omitempty"`
	NoRequest bool           `json:"no_request,omitempty"` // Error is ErrNoRequest
	Page      api.AccessPage `json:"page,omitzero"`
}

// serveAccess answers one accessRequest on c from a.
func serveAccess(c io.Writer, a Access, req accessRequest) error {
	ctx := context.Background()
	var ans accessAnswer
	var err error
	switch req.Do {
	case "":
		ans.Page, err = a.Page(ctx, req.Tokens, req.ID)
	case "approve", "deny":
		err = a.Decide(ctx, req.Tokens, req.ID, req.Do == "approve")
	case "revoke":
		err = a.Revoke(ctx, req.Tokens, req.Route)
	default:
		err = fmt.Errorf("unknown action %q", req.Do)
	}
	if err != nil {
		ans.Error, ans.NoRequest = err.Error(), errors.Is(err, ErrNoRequest)
	}
	return json.NewEncoder(c).Encode(ans)
}

func (u *UnixBroker) access(ctx context.Context, req accessRequest) (api.AccessPage, error) {
	c, err := brokerCall(ctx, u.Socket, brokerRequest{Op: "access", Access: &req})
	if err != nil {
		return api.AccessPage{}, err
	}
	defer c.Close()
	var ans accessAnswer
	if err := json.NewDecoder(bufio.NewReader(c)).Decode(&ans); err != nil {
		return api.AccessPage{}, err
	}
	switch {
	case ans.NoRequest:
		return api.AccessPage{}, ErrNoRequest
	case ans.Error != "":
		return api.AccessPage{}, errors.New(ans.Error)
	}
	return ans.Page, nil
}

// Page, Decide and Revoke make UnixBroker an Access.
func (u *UnixBroker) Page(ctx context.Context, tokens []string, id int64) (api.AccessPage, error) {
	return u.access(ctx, accessRequest{Tokens: tokens, ID: id})
}

func (u *UnixBroker) Decide(ctx context.Context, tokens []string, id int64, approve bool) error {
	do := "deny"
	if approve {
		do = "approve"
	}
	_, err := u.access(ctx, accessRequest{Tokens: tokens, Do: do, ID: id})
	return err
}

func (u *UnixBroker) Revoke(ctx context.Context, tokens []string, route api.Access) error {
	_, err := u.access(ctx, accessRequest{Tokens: tokens, Do: "revoke", Route: route})
	return err
}

var _ Access = (*UnixBroker)(nil)
