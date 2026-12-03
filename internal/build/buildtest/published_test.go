package buildtest

import (
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"io"
	"net/http"
	"slices"
	"testing"
	"testing/fstest"

	"github.com/devvmhq/devvm/internal/baseindex"
	"github.com/devvmhq/devvm/internal/image"
	"github.com/devvmhq/devvm/internal/minisign"
	"github.com/devvmhq/devvm/internal/ubuntu/ubuntutest"
)

// A publication is what devvm-basebuild publishes, its index's form one
// baseindex.Parse takes: the base's, record's and kernel's files, each
// listed with its SHA-256, size and contents, the root's file systems of
// its key. An alter's change is what's packed and listed.
func TestPublish(t *testing.T) {
	assets := fstest.MapFS{}
	for _, f := range image.BundleFiles() {
		assets["slim/"+f] = &fstest.MapFile{Data: []byte(f)}
	}
	s := Slim{Key: ubuntutest.NewKey(), Arch: "arm64", At: "20261128T000000Z", Assets: assets, TemplateSize: 1 << 20}
	const root = "0123456789ab"
	p, err := s.Publish(root, "base-20261128030000", func(role string, in map[string][]byte) {
		if role == baseindex.RoleKernel {
			in["config"] = []byte("altered")
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	i := s.Index(20261128030000, "2026-12-20", p)
	data, _ := json.Marshal(i)
	if _, err := baseindex.Parse(data); err != nil {
		t.Fatalf("Parse: %v", err)
	}
	// A second root on the bundle lists the bundle once.
	if two := s.Index(20261128030000, "2026-12-20", p, p); len(two.Roots) != 2 || len(two.Kernels) != 1 {
		t.Errorf("%d roots, %d kernels", len(two.Roots), len(two.Kernels))
	}
	for _, f := range slices.Concat(p.Root.Files, p.Kernel.Files) {
		got, err := Contents(p.Files[f.Name])
		if err != nil || !slices.Equal(got, f.Contents) || int64(len(p.Files[f.Name])) != f.Size {
			t.Errorf("%s: %v, %v", f.Name, got, err)
		}
	}
	for _, c := range p.Kernel.Files[0].Contents {
		if c.Name == "config" && c.Size != int64(len("altered")) {
			t.Errorf("the kernel's config: %+v", c)
		}
	}
	files := NewBaseSigners().Release(i, []Publication{p})
	if _, ok := files[baseindex.Name]; !ok || len(files) != 3+3 {
		t.Errorf("the release's files: %d", len(files))
	}
}

// A file's failures come in turn, a cut one from where a Range asks, and
// each request's Range is kept; then the file comes whole, with ranges.
func TestBaseServerFails(t *testing.T) {
	s := NewBaseServer(t)
	body := []byte("0123456789")
	s.Publish("base-1", map[string][]byte{"f": body})
	s.Fail("f", Failure{Status: http.StatusForbidden}, Failure{Cut: 4})
	get := func(rng string) (int, string) {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, s.URL+"/releases/download/base-1/f", http.NoBody)
		if err != nil {
			t.Fatal(err)
		}
		if rng != "" {
			req.Header.Set("Range", rng)
		}
		resp, err := s.Client().Do(req)
		if err != nil {
			return 0, ""
		}
		defer func() { _ = resp.Body.Close() }()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	if code, _ := get(""); code != http.StatusForbidden {
		t.Errorf("first: %d", code)
	}
	if code, b := get("bytes=2-"); code != http.StatusPartialContent || b != "2345" {
		t.Errorf("cut: %d %q", code, b)
	}
	if code, b := get("bytes=4-"); code != http.StatusPartialContent || b != "456789" {
		t.Errorf("then: %d %q", code, b)
	}
	if got := s.Ranges("f"); !slices.Equal(got, []string{"", "bytes=2-", "bytes=4-"}) {
		t.Errorf("ranges %q", got)
	}
}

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
