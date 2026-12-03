package buildtest

import (
	"bytes"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/devvmhq/devvm/internal/baseindex"
	"github.com/devvmhq/devvm/internal/minisign"
	"github.com/devvmhq/devvm/internal/minisign/minisigntest"
)

// BaseSigners are the three base keys of a test's own, by role, which
// sign a published base's index as minisign does.
type BaseSigners map[minisign.Role]minisigntest.Key

// NewBaseSigners makes three base keys.
func NewBaseSigners() BaseSigners {
	return BaseSigners{minisign.CI: minisigntest.NewKey(), minisign.Cosign: minisigntest.NewKey(), minisign.Recovery: minisigntest.NewKey()}
}

// Public is their public keys, by role, as devvm takes them.
func (s BaseSigners) Public() map[minisign.Role]string {
	pub := map[minisign.Role]string{}
	for r, k := range s {
		pub[r] = k.Public()
	}
	return pub
}

// Sign is index's signature files, named as a base's release holds them
// (minisign.SigName), by each of roles, with the trusted comment subject
// gives (minisign.Base.Comment).
func (s BaseSigners) Sign(index []byte, subject string, roles ...minisign.Role) map[string][]byte {
	sigs := map[string][]byte{}
	for _, r := range roles {
		sigs[minisign.SigName(baseindex.Name, r)] = s[r].Sign(index, minisign.Base.Comment(subject))
	}
	return sigs
}

// A BaseServer serves published bases over TLS as GitHub serves
// devvmhq/base's releases: releases/latest redirects to the newest
// release's page, and each release's files are at
// releases/download/<tag>/<name>. Every request is counted.
type BaseServer struct {
	*httptest.Server
	mu       sync.Mutex
	latest   string
	releases map[string]map[string][]byte
	requests int
	// fail is what a file's next requests get in place of it, by name;
	// ranges is each file's requests' Range headers, "" for none.
	fail   map[string][]Failure
	ranges map[string][]string
}

// A Failure is what a request for a file gets in place of it: a status
// (Status), or its first Cut bytes and then a connection that's cut, or
// with Hang, that sends nothing more until the client goes.
type Failure struct {
	Status int
	Cut    int64
	Hang   bool
}

// NewBaseServer starts a server, closed when t ends.
func NewBaseServer(t testing.TB) *BaseServer {
	s := NewBaseHandler()
	s.Server = httptest.NewTLSServer(s)
	t.Cleanup(s.Close)
	return s
}

// NewBaseHandler is a server's handler alone, with no listener, for a
// test that serves it on a network of its own.
func NewBaseHandler() *BaseServer {
	return &BaseServer{releases: map[string]map[string][]byte{}, fail: map[string][]Failure{}, ranges: map[string][]string{}}
}

// Fail has a file's next requests, one each, get fs in place of it.
func (s *BaseServer) Fail(name string, fs ...Failure) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.fail[name] = append(s.fail[name], fs...)
}

// Ranges is the Range header of each request for the file name, in order.
func (s *BaseServer) Ranges(name string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.ranges[name])
}

// Publish adds the release tag with files, replacing one of that tag,
// and makes it the latest.
func (s *BaseServer) Publish(tag string, files map[string][]byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.releases[tag] = files
	s.latest = tag
}

// Requests is how many requests the server has answered.
func (s *BaseServer) Requests() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.requests
}

// CA is the server's certificate as PEM, for the trusted CAs' folder.
func (s *BaseServer) CA() []byte {
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: s.Certificate().Raw})
}

// ServeHTTP answers r as GitHub would: a release's file with ranges, as
// its CDN serves them, and a strong ETag.
func (s *BaseServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	s.requests++
	p := r.URL.Path
	switch {
	case p == "/releases/latest" && s.latest != "":
		s.mu.Unlock()
		http.Redirect(w, r, "/releases/tag/"+s.latest, http.StatusFound)
	case strings.HasPrefix(p, "/releases/tag/") && s.releases[strings.TrimPrefix(p, "/releases/tag/")] != nil:
		s.mu.Unlock()
		w.WriteHeader(http.StatusOK)
	case strings.HasPrefix(p, "/releases/download/"):
		tag, name, _ := strings.Cut(strings.TrimPrefix(p, "/releases/download/"), "/")
		body, ok := s.releases[tag][name]
		s.ranges[name] = append(s.ranges[name], r.Header.Get("Range"))
		var f *Failure
		if fs := s.fail[name]; len(fs) > 0 {
			f, s.fail[name] = &fs[0], fs[1:]
		}
		s.mu.Unlock()
		s.serveFile(w, r, name, body, ok, f)
	default:
		s.mu.Unlock()
		http.NotFound(w, r)
	}
}

// serveFile serves body as name, unless it's not there (ok) or f fails
// the request.
func (s *BaseServer) serveFile(w http.ResponseWriter, r *http.Request, name string, body []byte, ok bool, f *Failure) {
	switch {
	case !ok:
		http.NotFound(w, r)
	case f != nil && f.Status != 0:
		w.WriteHeader(f.Status)
	case f != nil:
		// From the start a Range asks for, as GitHub's CDN answers it.
		start := 0
		if n, ok := strings.CutPrefix(r.Header.Get("Range"), "bytes="); ok {
			if at, err := strconv.Atoi(strings.TrimSuffix(n, "-")); err == nil {
				start = at
			}
		}
		start = min(max(start, 0), len(body))
		w.Header().Set("ETag", `"`+sum(body)+`"`)
		w.Header().Set("Content-Length", strconv.Itoa(len(body)-start))
		if start > 0 {
			w.Header().Set("Content-Range", "bytes "+strconv.Itoa(start)+"-"+strconv.Itoa(len(body)-1)+"/"+strconv.Itoa(len(body)))
			w.WriteHeader(http.StatusPartialContent)
		} else {
			w.WriteHeader(http.StatusOK)
		}
		_, _ = w.Write(body[start:min(start+int(f.Cut), len(body))])
		if fl, ok := w.(http.Flusher); ok {
			fl.Flush()
		}
		if f.Hang {
			<-r.Context().Done()
		}
		panic(http.ErrAbortHandler) // the connection cut
	default:
		w.Header().Set("ETag", `"`+sum(body)+`"`)
		http.ServeContent(w, r, name, time.Time{}, bytes.NewReader(body))
	}
}
