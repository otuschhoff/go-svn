package dav

import (
	"context"
	"crypto/subtle"
	"net/http"

	"github.com/otuschhoff/go-svn/server"
	"github.com/otuschhoff/go-svn/server/authz"
)

// AccessPolicy combines Basic authentication with mod_authz_svn-style access checks.
// A nil verifier means no authentication provider (ignore Authorization).
type AccessPolicy struct {
	Verify                     func(user, password string) bool
	SatisfyAny                 bool
	NoAuthWhenAnonymousAllowed bool
	Lowercase                  bool
	GroupFallback              func(user string) bool
	Header, Value              string // Optional header expression combined with valid-user.
	RequireAll                 bool
}

const basicRealm = `Basic realm="Subversion Repository"`

// IsWriteMethod reports whether method mutates repository state or locks.
func IsWriteMethod(method string) bool {
	switch method {
	case "MKACTIVITY", "CHECKOUT", "POST", "PUT", "MKCOL", "DELETE", "COPY", "MOVE", "PROPPATCH", "MERGE", "LOCK", "UNLOCK":
		return true
	default:
		return false
	}
}

func isValidAuthUsername(name string) bool {
	if name == "" {
		return false
	}
	for i := range len(name) {
		if name[i] < ' ' || name[i] == 0x7f {
			return false
		}
	}
	return true
}

// mod_authz_svn.c:949-1105. Explicit credentials force authentication
// under Satisfy Any; check_user_id runs before Basic for NoAuthWhenAnonymousAllowed.
func (h *Handler) login(w http.ResponseWriter, r *http.Request, anonOK bool) (string, bool) {
	a := h.Access
	authHeaders := r.Header.Values("Authorization")
	hasAuthHeader := len(authHeaders) > 0
	if a.Header != "" {
		match := subtle.ConstantTimeCompare([]byte(r.Header.Get(a.Header)), []byte(a.Value)) == 1
		if a.RequireAll && !match {
			h.sendHTML(w, r, http.StatusForbidden, "")
			return "", false
		}
		if !a.RequireAll && match && !hasAuthHeader {
			return "", true
		}
	}
	if a.NoAuthWhenAnonymousAllowed && anonOK {
		// httpd 2.4 rejects OK with a null user (mod_authz_svn_tests.py:325-330).
		h.sendHTML(w, r, http.StatusInternalServerError, "")
		return "", false
	}
	if a.Verify == nil || a.SatisfyAny && !hasAuthHeader && anonOK {
		return "", true
	}
	if len(authHeaders) != 1 || authHeaders[0] == "" {
		w.Header().Set("WWW-Authenticate", basicRealm)
		h.sendHTML(w, r, http.StatusUnauthorized, "")
		return "", false
	}
	name, pw, ok := r.BasicAuth()
	if !ok || !isValidAuthUsername(name) || !a.Verify(name, pw) {
		w.Header().Set("WWW-Authenticate", basicRealm)
		h.sendHTML(w, r, http.StatusUnauthorized, "")
		return "", false
	}
	return name, true
}

func (a *AccessPolicy) member(user string) bool {
	return a != nil && a.GroupFallback != nil && a.GroupFallback(user)
}

func (a *AccessPolicy) username(user string) string {
	if a == nil || !a.Lowercase {
		return user
	}
	// apr_tolower operates on bytes, not Unicode (mod_authz_svn.c:540-565).
	// Return user without allocating when no ASCII uppercase byte is present.
	for i := range len(user) {
		if user[i] < 'A' || user[i] > 'Z' {
			continue
		}
		b := []byte(user)
		for j := i; j < len(b); j++ {
			if b[j] >= 'A' && b[j] <= 'Z' {
				b[j] += 'a' - 'A'
			}
		}
		return string(b)
	}
	return user
}

func (q *request) authorize(h *Handler) bool {
	var err error
	if h.AuthzFile != "" {
		// mod_authz_svn.c:414-536. Resolve ^/ against this repository, not the request path.
		q.rules, err = server.LoadAuthzFile(q.ctx, q.repository, q.youngest, h.AuthzFile)
	}
	allowed := func(user string) bool {
		q.authzUser = user
		return err == nil && q.requestAllowed()
	}
	user := ""
	a := h.Access
	if a != nil {
		var ok bool
		user, ok = h.login(q.w, q.r, (a.SatisfyAny || a.NoAuthWhenAnonymousAllowed) && allowed(""))
		if !ok {
			return false
		}
	} else if h.User != nil {
		user = h.User(q.r)
	}
	q.SetUser(user)
	q.repository = q.repository.WithUser(user)
	if a.member(user) {
		// Non-authoritative: group membership grants every denied subrequest too.
		q.rules = nil
		return true
	}
	if !allowed(a.username(user)) {
		h.denyUser(q, user)
		return false
	}
	if q.rules != nil {
		q.SetAuthz(q.checkAccess)
	}
	return true
}

// checkAccess adapts the authz rules to the session callback.
func (q *request) checkAccess(_ context.Context, p string, write, recursive bool) (bool, error) {
	need := authz.Read
	if recursive {
		need |= authz.Recursive
	}
	if write {
		need |= authz.Write
	}
	return q.allowed(p, need), nil
}

func (h *Handler) denyUser(q *request, user string) {
	status := http.StatusForbidden
	if h.Access != nil && user != "" {
		q.w.Header().Set("WWW-Authenticate", basicRealm)
		if h.Access.GroupFallback != nil {
			status = http.StatusUnauthorized
		}
	}
	h.sendHTML(q.w, q.r, status, "")
}
