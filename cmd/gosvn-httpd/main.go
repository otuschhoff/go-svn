// Command gosvn-httpd serves a Subversion repository or parent directory over HTTP.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/otuschhoff/go-svn/internal/buildinfo"
	"github.com/otuschhoff/go-svn/internal/cacheflags"
	"github.com/otuschhoff/go-svn/server/dav"
	"github.com/otuschhoff/go-svn/server/userdb"
)

func main() {
	var h dav.Handler
	showVersion := flag.Bool("version", false, "print program version and exit")
	addr := flag.String("listen", "127.0.0.1:8080", "HTTP listen address")
	flag.StringVar(&h.ParentPath, "parent-path", "", "directory of repositories")
	flag.StringVar(&h.MountPath, "mount-path", "", "decoded URL prefix, e.g. /svn")
	flag.StringVar(&h.RootPath, "root-path", "", "single repository")
	flag.StringVar(&h.AuthzFile, "authz-file", "", "Subversion access rules")
	flag.BoolVar(&h.DisableV2, "disable-v2", false, "advertise HTTPv1 only")
	file := flag.String("password-file", "", "htpasswd file (bcrypt or {SHA}) for Basic authentication")
	require := flag.Bool("require-user", false, "require Basic authentication for reads as well as writes")
	config := flag.String("locations", "", "JSON location and redirect configuration (see cmd/gosvn-httpd/README.md)")
	maxReq := flag.Uint64("max-request-size", 0, "maximum HTTP request body in MiB (0 disables)")
	maxConcurrentRequests := flag.Int("max-concurrent-requests", 0, "maximum concurrent HTTP requests (0 unlimited)")
	tlsCert := flag.String("tls-cert", "", "TLS certificate file (PEM)")
	tlsKey := flag.String("tls-key", "", "TLS private key file (PEM)")
	readTimeout := flag.Duration("read-timeout", 0, "HTTP read timeout (0 unlimited)")
	writeTimeout := flag.Duration("write-timeout", 0, "HTTP write timeout (0 unlimited)")
	var locations []string
	flag.Func("location", "repeatable /mount=parent:DIR or /mount=repo:DIR", func(s string) error { locations = append(locations, s); return nil })
	buildCache := cacheflags.Register(flag.CommandLine)
	flag.Parse()
	if *showVersion {
		_, _ = fmt.Fprintf(os.Stdout, "gosvn-httpd, version %s\n", buildinfo.String())
		return
	}
	h.Cache = buildCache()
	if limit := *maxReq; limit < 1<<43 {
		h.MaxRequestSize = int64(limit) << 20
	} else {
		log.Fatal("--max-request-size out of range")
	}
	handler := buildHandler(h, *file, *require, locations, *config)
	if (*tlsCert == "") != (*tlsKey == "") {
		log.Fatal("specify both --tls-cert and --tls-key")
	}
	if *maxConcurrentRequests < 0 || *readTimeout < 0 || *writeTimeout < 0 {
		log.Fatal("concurrency limit and timeouts must not be negative")
	}
	if *maxConcurrentRequests > 0 {
		handler = limitConcurrency(*maxConcurrentRequests, handler)
	}
	s := &http.Server{
		Addr:              *addr,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       *readTimeout,
		WriteTimeout:      *writeTimeout,
		IdleTimeout:       60 * time.Second,
	}
	serve(s, *tlsCert, *tlsKey)
}

func serve(s *http.Server, tlsCert, tlsKey string) {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = s.Shutdown(shutdownCtx)
	}()
	var err error
	if tlsCert != "" {
		err = s.ListenAndServeTLS(tlsCert, tlsKey)
	} else {
		err = s.ListenAndServe()
	}
	stop()
	if err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatal(err)
	}
}

func buildHandler(h dav.Handler, file string, require bool, locations []string, config string) http.Handler {
	if require && file == "" {
		log.Fatal("--require-user needs --password-file")
	}
	if h.ParentPath != "" && h.RootPath != "" || config == "" && len(locations) == 0 && h.ParentPath == "" && h.RootPath == "" {
		log.Fatal("specify exactly one of --parent-path and --root-path")
	}
	var passwords string
	var verify func(string, string) bool
	if file != "" {
		data, e := os.ReadFile(file) //nolint:gosec // operator-configured --password-file
		if e != nil {
			log.Fatal(e)
		}
		passwords = string(data)
		verify, e = reloadingVerifier(file)
		if e != nil {
			log.Fatal(e)
		}
	}
	wrap := func(loc dav.Handler) http.Handler {
		if verify != nil {
			return basicWithVerifier(loc, verify, require)
		}
		return &loc
	}
	if len(locations) == 0 && config == "" {
		return wrap(h)
	}
	return mountLocations(h, locations, config, passwords, wrap)
}

func mountLocations(h dav.Handler, locations []string, config, passwords string, wrap func(dav.Handler) http.Handler) http.Handler {
	mux := http.NewServeMux()
	mount := func(prefix string, next http.Handler) {
		prefix = strings.TrimSuffix(prefix, "/")
		if prefix != "" && (!strings.HasPrefix(prefix, "/") || path.Clean(prefix) != prefix) {
			log.Fatalf("invalid mount %q", prefix)
		}
		pattern := (&url.URL{Path: prefix}).EscapedPath()
		if pattern != "" {
			mux.Handle(pattern, next)
		}
		mux.Handle(pattern+"/", next)
	}
	if h.RootPath != "" || h.ParentPath != "" {
		mount(h.MountPath, wrap(h))
	}
	for _, spec := range locations {
		loc := parseLocation(h, spec)
		mount(loc.MountPath, wrap(loc))
	}
	if config != "" {
		configured, err := configure(config, h, passwords, mount, mux)
		if err != nil {
			log.Fatal(err)
		}
		return configured
	}
	return mux
}

func parseLocation(loc dav.Handler, spec string) dav.Handler {
	prefix, target, _ := strings.Cut(spec, "=")
	kind, dir, _ := strings.Cut(target, ":")
	if prefix == "" || dir == "" || (kind != "repo" && kind != "parent") {
		log.Fatalf("invalid location %q", spec)
	}
	loc.MountPath, loc.RootPath, loc.ParentPath = prefix, "", ""
	if kind == "repo" {
		loc.RootPath = dir
	} else {
		loc.ParentPath = dir
	}
	return loc
}

func limitConcurrency(limit int, next http.Handler) http.Handler {
	sem := make(chan struct{}, limit)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case sem <- struct{}{}:
			defer func() { <-sem }()
			next.ServeHTTP(w, r)
		default:
			http.Error(w, http.StatusText(http.StatusServiceUnavailable), http.StatusServiceUnavailable)
		}
	})
}

const realm = `Basic realm="Subversion Repository"`

type challenge struct{ http.ResponseWriter }

func (w challenge) WriteHeader(n int) {
	if n == http.StatusForbidden {
		w.Header().Set("WWW-Authenticate", realm)
		n = http.StatusUnauthorized
	}
	w.ResponseWriter.WriteHeader(n)
}

func reloadingVerifier(filePath string) (func(string, string) bool, error) {
	info, err := os.Stat(filePath)
	if err != nil {
		return nil, fmt.Errorf("stat password file: %w", err)
	}
	data, err := os.ReadFile(filePath) //nolint:gosec // operator-configured --password-file
	if err != nil {
		return nil, fmt.Errorf("read password file: %w", err)
	}
	var mu sync.Mutex
	modTime, size := info.ModTime(), info.Size()
	verify := userdb.HTPasswdFile(string(data))
	return func(name, password string) bool {
		mu.Lock()
		if st, statErr := os.Stat(filePath); statErr == nil && (st.ModTime() != modTime || st.Size() != size) {
			if raw, readErr := os.ReadFile(filePath); readErr == nil { //nolint:gosec // operator-configured --password-file
				verify = userdb.HTPasswdFile(string(raw))
				modTime, size = st.ModTime(), st.Size()
			}
		}
		fn := verify
		mu.Unlock()
		return fn(name, password)
	}, nil
}

func basic(h dav.Handler, data string, require bool) http.Handler {
	return basicWithVerifier(h, userdb.HTPasswdFile(data), require)
}

func basicWithVerifier(h dav.Handler, verify func(string, string) bool, require bool) http.Handler {
	h.User = func(r *http.Request) string { user, _, _ := r.BasicAuth(); return user }
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Keep anonymous reads, but require a known author for commits when
		// a password file is configured (davautocheck.sh:605-609).
		if !require && r.Header.Get("Authorization") == "" && !dav.IsWriteMethod(r.Method) {
			h.ServeHTTP(challenge{w}, r)
			return
		}
		name, password, ok := r.BasicAuth()
		if !ok || !verify(name, password) {
			w.Header().Set("WWW-Authenticate", realm)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		h.ServeHTTP(w, r)
	})
}
