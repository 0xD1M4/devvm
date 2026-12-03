package buildtest

import (
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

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
}

// NewBaseServer starts a server, closed when t ends.
func NewBaseServer(t testing.TB) *BaseServer {
	s := &BaseServer{releases: map[string]map[string][]byte{}}
	s.Server = httptest.NewTLSServer(http.HandlerFunc(s.serve))
	t.Cleanup(s.Close)
	return s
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

func (s *BaseServer) serve(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.requests++
	p := r.URL.Path
	switch {
	case p == "/releases/latest" && s.latest != "":
		http.Redirect(w, r, "/releases/tag/"+s.latest, http.StatusFound)
	case strings.HasPrefix(p, "/releases/tag/") && s.releases[strings.TrimPrefix(p, "/releases/tag/")] != nil:
		w.WriteHeader(http.StatusOK)
	case strings.HasPrefix(p, "/releases/download/"):
		tag, name, _ := strings.Cut(strings.TrimPrefix(p, "/releases/download/"), "/")
		body, ok := s.releases[tag][name]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(body)
	default:
		http.NotFound(w, r)
	}
}
