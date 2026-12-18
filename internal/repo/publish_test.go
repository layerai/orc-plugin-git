package repo

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/layerai/orc-plugin-git/internal/gittest"
)

// host plays orc: it makes the plugin's requests, adds the credential and
// streams stored files.
type host struct {
	store    map[string][]byte
	requests []HTTPRequest
}

func (h *host) put(data []byte) File {
	sum := sha256.Sum256(data)
	ref := "sha256:" + hex.EncodeToString(sum[:])
	h.store[ref] = data
	return File{Ref: ref, Size: int64(len(data)), MediaType: "image/png"}
}

func (h *host) do(req HTTPRequest) (*HTTPResponse, error) {
	h.requests = append(h.requests, req)

	body := io.Reader(bytes.NewReader(req.Body))
	if req.BodyRef != "" {
		body = bytes.NewReader(h.store[req.BodyRef])
	}
	r, err := http.NewRequest(req.Method, req.URL, body)
	if err != nil {
		return nil, err
	}
	for k, v := range req.Headers {
		r.Header.Set(k, v)
	}
	if req.Credential == Credential {
		r.Header.Set("Authorization", "Basic "+gittest.Credential)
	}

	resp, err := http.DefaultClient.Do(r)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)

	headers := map[string]string{}
	for k := range resp.Header {
		headers[strings.ToLower(k)] = resp.Header.Get(k)
	}
	return &HTTPResponse{Status: resp.StatusCode, Headers: headers, Body: data}, nil
}

func newClient(s *gittest.Server, h *host) *Client {
	return &Client{
		Do: h.do, URL: s.URL, Branch: "main", Path: "creatives",
		Author: Signature{Name: "orc", Email: "orc@example.com"},
		Now:    func() time.Time { return time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC) },
	}
}

func tile(locale string, version int, f File) Request {
	return Request{
		Deliverable: "deliverable.tile[test.tile," + locale + "]",
		Hash:        "sha256:feed",
		Creative:    "ff_tile_" + locale + "_v" + string(rune('0'+version)),
		Version:     version,
		Target:      &Target{ID: "test.tile"},
		Files:       []File{f},
		Text:        map[string]string{"headline": "Winter is here"},
	}
}

func TestPublishCommitsPointersAndUploadsToLFS(t *testing.T) {
	s := gittest.New(t)
	h := &host{store: map[string][]byte{}}
	c := newClient(s, h)

	png := h.put([]byte("\x89PNG the English tile"))
	pub, err := c.Publish(tile("en", 1, png))
	if err != nil {
		t.Fatal(err)
	}
	if pub.ExternalID != "creatives/tile/test.tile/en" || pub.URL != "" {
		t.Errorf("published = %+v", pub)
	}

	want := []string{"creatives/tile/test.tile/en/.gitattributes", "creatives/tile/test.tile/en/ff_tile_en_v1.png", "creatives/tile/test.tile/en/manifest.json"}
	if got := s.Files(t, "main"); !slices.Equal(got, want) {
		t.Fatalf("files = %v, want %v", got, want)
	}

	oid := strings.TrimPrefix(png.Ref, "sha256:")
	pointer := s.Show(t, "main", "creatives/tile/test.tile/en/ff_tile_en_v1.png")
	if pointer != "version https://git-lfs.github.com/spec/v1\noid sha256:"+oid+"\nsize 21\n" {
		t.Errorf("pointer = %q", pointer)
	}
	if data, ok := s.LFS(oid); !ok || !bytes.Equal(data, h.store[png.Ref]) {
		t.Errorf("LFS holds %q", data)
	}
	if attrs := s.Show(t, "main", "creatives/tile/test.tile/en/.gitattributes"); attrs != "/ff_tile_en_v1.png filter=lfs diff=lfs merge=lfs -text\n" {
		t.Errorf(".gitattributes = %q", attrs)
	}
	if manifest := s.Show(t, "main", "creatives/tile/test.tile/en/manifest.json"); !strings.Contains(manifest, `"headline": "Winter is here"`) || !strings.Contains(manifest, `"name": "ff_tile_en_v1.png"`) {
		t.Errorf("manifest = %s", manifest)
	}
	if log := gittest.Git(t, s.Dir, "log", "--format=%an <%ae> %s"); log != "orc <orc@example.com> orc: publish ff_tile_en_v1\n" {
		t.Errorf("log = %q", log)
	}
	gittest.Git(t, s.Dir, "fsck", "--strict")

	// The upload went with the action's own authorization, never the git
	// credential, and the file streamed from the store.
	for _, r := range h.requests {
		if strings.Contains(r.URL, "/lfs/") && !strings.Contains(r.URL, "/info/lfs/") && r.Credential != "" {
			t.Errorf("the git credential went to %s", r.URL)
		}
	}
}

func TestPublishBuildsOnWhatTheBranchHolds(t *testing.T) {
	s := gittest.New(t)
	h := &host{store: map[string][]byte{}}
	c := newClient(s, h)

	// A commit someone else made stays.
	work := t.TempDir()
	gittest.Git(t, work, "clone", "--quiet", s.Dir, ".")
	gittest.Git(t, work, "commit", "--quiet", "--allow-empty", "-m", "start")
	gittest.Git(t, work, "push", "--quiet", "origin", "HEAD:main")
	if err := writeFile(work, "README.md", "the team's creatives\n"); err != nil {
		t.Fatal(err)
	}
	gittest.Git(t, work, "add", "README.md")
	gittest.Git(t, work, "commit", "--quiet", "-m", "readme")
	gittest.Git(t, work, "push", "--quiet", "origin", "HEAD:main")

	en := h.put([]byte("en v1"))
	de := h.put([]byte("de v1"))
	if _, err := c.Publish(tile("en", 1, en)); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Publish(tile("de", 1, de)); err != nil {
		t.Fatal(err)
	}

	// A new version replaces the old one in its directory.
	de2 := h.put([]byte("de v2"))
	req := tile("de", 2, de2)
	req.Previous = &Published{ExternalID: "creatives/tile/test.tile/de"}
	if _, err := c.Publish(req); err != nil {
		t.Fatal(err)
	}

	want := []string{
		"README.md",
		"creatives/tile/test.tile/de/.gitattributes", "creatives/tile/test.tile/de/ff_tile_de_v2.png", "creatives/tile/test.tile/de/manifest.json",
		"creatives/tile/test.tile/en/.gitattributes", "creatives/tile/test.tile/en/ff_tile_en_v1.png", "creatives/tile/test.tile/en/manifest.json",
	}
	if got := s.Files(t, "main"); !slices.Equal(got, want) {
		t.Fatalf("files = %v, want %v", got, want)
	}

	// Publishing the same version again changes nothing.
	pushes := s.Pushes()
	if _, err := c.Publish(req); err != nil {
		t.Fatal(err)
	}
	if s.Pushes() != pushes {
		t.Errorf("publishing what the branch holds pushed again")
	}

	// Retiring removes the directory and the ones it leaves empty.
	if err := c.Retire("deliverable.tile[test.tile,de]", "creatives/tile/test.tile/de"); err != nil {
		t.Fatal(err)
	}
	if err := c.Retire("deliverable.tile[test.tile,en]", "creatives/tile/test.tile/en"); err != nil {
		t.Fatal(err)
	}
	if got := s.Files(t, "main"); !slices.Equal(got, []string{"README.md"}) {
		t.Errorf("files after retiring = %v", got)
	}
	gittest.Git(t, s.Dir, "fsck", "--strict")

	// Nothing outside the path is ever removed.
	if err := c.Retire("deliverable.x", "README.md"); err == nil {
		t.Errorf("retiring a file outside the path succeeded")
	}
}

func TestPublishCommitsAgainWhenTheBranchMoves(t *testing.T) {
	s := gittest.New(t)
	h := &host{store: map[string][]byte{}}
	c := newClient(s, h)
	if _, err := c.Publish(tile("en", 1, h.put([]byte("en")))); err != nil {
		t.Fatal(err)
	}

	// Someone pushes between the plugin reading the tip and pushing.
	work := t.TempDir()
	gittest.Git(t, work, "clone", "--quiet", s.Dir, ".")
	moved := false
	s.BeforePush = func() {
		if moved {
			return
		}
		moved = true
		_ = writeFile(work, "notes.txt", "a note\n")
		gittest.Git(t, work, "add", "notes.txt")
		gittest.Git(t, work, "commit", "--quiet", "-m", "note")
		gittest.Git(t, work, "push", "--quiet", s.Dir, "HEAD:main")
	}

	var logs []string
	c.Log = func(_, message string) { logs = append(logs, message) }
	pushes := s.Pushes()
	if _, err := c.Publish(tile("de", 1, h.put([]byte("de")))); err != nil {
		t.Fatal(err)
	}
	if !moved || s.Pushes()-pushes != 2 || len(logs) != 1 || !strings.Contains(logs[0], "moved") {
		t.Errorf("moved = %v, pushes = %d, logs = %v: want a refused push, then one on the new tip", moved, s.Pushes()-pushes, logs)
	}
	files := s.Files(t, "main")
	if !slices.Contains(files, "notes.txt") || !slices.Contains(files, "creatives/tile/test.tile/de/ff_tile_de_v1.png") {
		t.Errorf("files = %v", files)
	}
}

func TestBadConfig(t *testing.T) {
	h := &host{store: map[string][]byte{}}
	for _, c := range []*Client{
		{Do: h.do, Branch: "main"},
		{Do: h.do, URL: "https://user:secret@example.com/r.git", Branch: "main"},
		{Do: h.do, URL: "https://example.com/r.git", Branch: "a..b"},
	} {
		_, err := c.Publish(tile("en", 1, h.put([]byte("x"))))
		if e, ok := err.(*Error); !ok || e.Code != CodeInvalidInput { //nolint:errorlint // the client returns its errors unwrapped
			t.Errorf("%+v: err = %v", c, err)
		}
	}
	if len(h.requests) != 0 {
		t.Errorf("a bad config made requests: %+v", h.requests)
	}
}
