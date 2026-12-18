// Package gittest serves a bare repository over git's smart HTTP protocol
// with git http-backend, behind a fake Git LFS server, for the tests.
package gittest

import (
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// Server is a repository at URL, served by git http-backend, whose LFS
// store keeps what is uploaded to it.
type Server struct {
	// URL is the repository's URL, ending in .git.
	URL string

	// Dir is the bare repository on disk.
	Dir string

	mu      sync.Mutex
	lfs     map[string][]byte
	auth    []string
	lfsAuth []string
	pushes  int

	// BeforePush, when set, runs before each push reaches git, as another
	// writer would.
	BeforePush func()
}

// User and Password are what the server accepts, as HTTP basic auth.
const (
	User     = "x-access-token"
	Password = "token-e2e"
)

// Credential is the value of ORC_CREDENTIAL_GIT that the server accepts.
var Credential = base64.StdEncoding.EncodeToString([]byte(User + ":" + Password))

// New starts a server with an empty repository. It skips the test when git
// is not installed.
func New(t *testing.T) *Server {
	t.Helper()
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git is not installed")
	}

	root := t.TempDir()
	s := &Server{Dir: filepath.Join(root, "creatives.git"), lfs: map[string][]byte{}}
	Git(t, root, "init", "--quiet", "--bare", "--initial-branch=main", s.Dir)
	for _, kv := range [][2]string{{"http.receivepack", "true"}, {"uploadpack.allowFilter", "true"}, {"uploadpack.allowAnySHA1InWant", "true"}} {
		Git(t, s.Dir, "config", kv[0], kv[1])
	}

	backend := &cgi.Handler{
		Path:       gitPath,
		Args:       []string{"http-backend"},
		Env:        []string{"GIT_PROJECT_ROOT=" + root, "GIT_HTTP_EXPORT_ALL=1", "HOME=" + root},
		InheritEnv: []string{"PATH"},
	}

	mux := http.NewServeMux()
	mux.HandleFunc("POST /creatives.git/info/lfs/objects/batch", s.batch)
	mux.HandleFunc("PUT /lfs/{oid}", s.upload)
	mux.HandleFunc("POST /lfs/verify", s.verify)
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.auth = append(s.auth, r.Header.Get("Authorization"))
		before := s.BeforePush
		if strings.HasSuffix(r.URL.Path, "/git-receive-pack") {
			s.pushes++
		}
		s.mu.Unlock()

		if user, password, ok := r.BasicAuth(); !ok || user != User || password != Password {
			w.Header().Set("WWW-Authenticate", `Basic realm="git"`)
			http.Error(w, "authentication required", http.StatusUnauthorized)
			return
		}
		if before != nil && strings.HasSuffix(r.URL.Path, "/git-receive-pack") {
			before()
		}
		backend.ServeHTTP(w, r)
	})

	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	s.URL = server.URL + "/creatives.git"

	return s
}

func (s *Server) batch(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	s.auth = append(s.auth, r.Header.Get("Authorization"))
	s.mu.Unlock()

	if _, password, ok := r.BasicAuth(); !ok || password != Password {
		http.Error(w, `{"message":"credentials needed"}`, http.StatusUnauthorized)
		return
	}

	var req struct {
		Operation string `json:"operation"`
		Objects   []struct {
			OID  string `json:"oid"`
			Size int64  `json:"size"`
		} `json:"objects"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)

	base := "http://" + r.Host
	var objects []map[string]any
	for _, o := range req.Objects {
		out := map[string]any{"oid": o.OID, "size": o.Size}
		s.mu.Lock()
		_, have := s.lfs[o.OID]
		s.mu.Unlock()
		if !have {
			out["actions"] = map[string]any{
				"upload": map[string]any{"href": base + "/lfs/" + o.OID, "header": map[string]string{"Authorization": "RemoteAuth upload-" + o.OID}},
				"verify": map[string]any{"href": base + "/lfs/verify", "header": map[string]string{"Authorization": "RemoteAuth verify"}},
			}
		}
		objects = append(objects, out)
	}

	w.Header().Set("Content-Type", "application/vnd.git-lfs+json")
	_ = json.NewEncoder(w).Encode(map[string]any{"transfer": "basic", "objects": objects})
}

func (s *Server) upload(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lfsAuth = append(s.lfsAuth, r.Header.Get("Authorization"))
	if r.ContentLength != int64(len(body)) || r.Header.Get("Authorization") != "RemoteAuth upload-"+r.PathValue("oid") {
		http.Error(w, "no length, or not the action's authorization", http.StatusBadRequest)
		return
	}
	s.lfs[r.PathValue("oid")] = body
}

func (s *Server) verify(w http.ResponseWriter, r *http.Request) {
	var o struct {
		OID string `json:"oid"`
	}
	_ = json.NewDecoder(r.Body).Decode(&o)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lfsAuth = append(s.lfsAuth, r.Header.Get("Authorization"))
	if _, ok := s.lfs[o.OID]; !ok {
		http.Error(w, `{"message":"not uploaded"}`, http.StatusNotFound)
	}
}

// LFS returns what the LFS store holds for an object, and whether it has it.
func (s *Server) LFS(oid string) ([]byte, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	data, ok := s.lfs[oid]
	return data, ok
}

// LFSObjects counts the objects in the LFS store.
func (s *Server) LFSObjects() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.lfs)
}

// Auth lists the Authorization headers of the requests to the repository
// and the batch API; LFSAuth those of uploads and verifications.
func (s *Server) Auth() (repo, lfs []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.auth...), append([]string(nil), s.lfsAuth...)
}

// Pushes counts the pushes the server received.
func (s *Server) Pushes() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pushes
}

// Git runs git in dir and returns its output, failing the test on an error.
func Git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.com", "GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.com")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return string(out)
}

// Show returns a file at the tip of the branch, or "" when it is not there.
func (s *Server) Show(t *testing.T, branch, path string) string {
	t.Helper()
	cmd := exec.Command("git", "show", branch+":"+path)
	cmd.Dir = s.Dir
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	return string(out)
}

// Files lists the files at the tip of the branch.
func (s *Server) Files(t *testing.T, branch string) []string {
	t.Helper()
	out := strings.TrimSpace(Git(t, s.Dir, "ls-tree", "-r", "--name-only", branch))
	if out == "" {
		return nil
	}
	return strings.Split(out, "\n")
}
