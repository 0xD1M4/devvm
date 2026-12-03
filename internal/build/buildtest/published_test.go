package buildtest

import (
	"crypto/x509"
	"encoding/pem"
	"io"
	"net/http"
	"testing"

	"github.com/devvmhq/devvm/internal/baseindex"
	"github.com/devvmhq/devvm/internal/minisign"
)

// The server answers as GitHub's releases do: releases/latest goes to the
// newest release's page, a release's files are at releases/download, and
// anything else is a 404; CA is the certificate it serves, and each
// request is counted. The signers' signatures check out as the base
// keys' do, two of three with the subject they were given.
func TestBaseServer(t *testing.T) {
	s := NewBaseServer(t)
	keys := NewBaseSigners()
	index := []byte(`{"format":1}`)
	files := keys.Sign(index, "1 20261209031700 2027-01-08", minisign.CI, minisign.Cosign)
	files[baseindex.Name] = index
	s.Publish("base-20261209031700", files)

	block, _ := pem.Decode(s.CA())
	if block == nil {
		t.Fatal("CA isn't PEM")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil || !cert.Equal(s.Certificate()) {
		t.Fatalf("CA: %v", err)
	}
	c := s.Client()
	// get is path's status, where its redirects ended, and its body.
	get := func(path string) (code int, end string, body []byte) {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, s.URL+path, http.NoBody)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		body, _ = io.ReadAll(resp.Body)
		return resp.StatusCode, resp.Request.URL.Path, body
	}
	if code, end, _ := get("/releases/latest"); code != http.StatusOK || end != "/releases/tag/base-20261209031700" {
		t.Errorf("latest: %d at %s", code, end)
	}
	if code, _, body := get("/releases/download/base-20261209031700/" + baseindex.Name); code != http.StatusOK || string(body) != string(index) {
		t.Errorf("the index: %d %q", code, body)
	}
	for _, path := range []string{"/releases/download/base-20261209031700/nope", "/releases/download/base-1/" + baseindex.Name, "/releases/tag/base-1", "/x"} {
		if code, _, _ := get(path); code != http.StatusNotFound {
			t.Errorf("%s: %d", path, code)
		}
	}
	if s.Requests() != 7 {
		t.Errorf("%d requests, want 7", s.Requests())
	}
	ks, err := minisign.NewKeys(minisign.Base, keys.Public())
	if err != nil {
		t.Fatal(err)
	}
	sigs := map[minisign.Role][]byte{}
	for _, r := range []minisign.Role{minisign.CI, minisign.Cosign} {
		sigs[r] = files[minisign.SigName(baseindex.Name, r)]
	}
	if subject, err := ks.Verify(index, sigs); err != nil || subject != "1 20261209031700 2027-01-08" {
		t.Errorf("Verify = %q, %v", subject, err)
	}
}
