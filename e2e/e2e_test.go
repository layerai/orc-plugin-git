// Package e2e runs the plugin inside orc against a repository served by git
// http-backend, behind a fake LFS server: orc init, build and publish, then
// a change that publishes a new version, then a removal that retires it.
package e2e

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/layerai/orc-plugin-git/internal/gittest"
)

// ---- Project ----

func repoRoot() string {
	_, file, _, _ := runtime.Caller(0)
	return filepath.Join(filepath.Dir(file), "..")
}

func buildPlugin(t *testing.T, dir string) {
	t.Helper()
	cmd := exec.Command("go", "build", "-buildmode=c-shared", "-o", filepath.Join(dir, "git.wasm"), ".")
	cmd.Dir = repoRoot()
	cmd.Env = append(os.Environ(), "GOOS=wasip1", "GOARCH=wasm")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("building the plugin: %v\n%s", err, out)
	}
}

func write(t *testing.T, root, rel, content string) {
	t.Helper()
	path := filepath.Join(root, rel)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// orc runs the orc CLI pinned in go.mod and returns its output and error.
func orc(args ...string) (string, error) {
	cmd := exec.Command("go", append([]string{"tool", "orc"}, args...)...)
	cmd.Dir = repoRoot()
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	err := cmd.Run()
	return out.String(), err
}

func mustOrc(t *testing.T, args ...string) string {
	t.Helper()
	out, err := orc(args...)
	if err != nil {
		t.Fatalf("orc %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return out
}

const copyDoc = `version: orc/v1
kind: Copy
name: tagline
text: { en: The festival is here, de: Das Fest beginnt }
`

// project is a project whose tiles are built by orc's placeholder generator
// and conformed to a local target, which makes them real images, and
// published to a git repository.
func project(t *testing.T, s *gittest.Server) string {
	t.Helper()
	t.Setenv("ORC_CACHE_DIR", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("ORC_CREDENTIAL_GIT", gittest.Credential)

	root := t.TempDir()
	buildPlugin(t, root)
	write(t, root, "project.yaml", fmt.Sprintf(`version: orc/v1
kind: Project
name: git-e2e
plugins:
  git: { path: git.wasm, config: { url: %q, author_name: orc-e2e, author_email: orc@example.com } }
routes:
  generate:
    "*": placeholder
  publish:
    "*": git
locales: [en, de]
`, s.URL))
	write(t, root, "target.yaml", `version: orc-targets/v1
id: test.tile
network: test
placement: Tile
media: [image]
aspect_ratios: ["2:1"]
size: [64, 32]
text:
  headline: { hard: 30 }
`)
	write(t, root, "copy.yaml", copyDoc)
	write(t, root, "assets.yaml", `version: orc/v1
kind: Asset
name: key_art
recipe: image.key_art
prompt: the yeti at the festival gate
`)
	write(t, root, "deliverables.yaml", `version: orc/v1
kind: Deliverable
name: tile
from: asset.key_art
matrix:
  target: [test.tile]
  locale: project.locales
text: { headline: copy.tagline }
`)

	return root
}

func TestPublishToGit(t *testing.T) {
	s := gittest.New(t)
	root := project(t, s)

	out := mustOrc(t, "init", "--yes", root)
	if !strings.Contains(out, "127.0.0.1") {
		t.Errorf("init did not ask for the repository's host:\n%s", out)
	}
	mustOrc(t, "build", "--yes", root)
	out = mustOrc(t, "publish", "--yes", root)
	if !strings.Contains(out, "Publish complete: 2 published") {
		t.Fatalf("publish output:\n%s", out)
	}

	want := []string{
		"creatives/tile/test.tile/de/.gitattributes", "creatives/tile/test.tile/de/manifest.json", "creatives/tile/test.tile/de/tile_test_tile_de_v1.png",
		"creatives/tile/test.tile/en/.gitattributes", "creatives/tile/test.tile/en/manifest.json", "creatives/tile/test.tile/en/tile_test_tile_en_v1.png",
	}
	if got := s.Files(t, "main"); !slices.Equal(got, want) {
		t.Fatalf("files = %v, want %v", got, want)
	}
	if log := gittest.Git(t, s.Dir, "log", "--format=%an %s"); log != "orc-e2e orc: publish tile_test_tile_en_v1\norc-e2e orc: publish tile_test_tile_de_v1\n" &&
		log != "orc-e2e orc: publish tile_test_tile_de_v1\norc-e2e orc: publish tile_test_tile_en_v1\n" {
		t.Errorf("log = %q", log)
	}

	// The tile is a pointer to the PNG orc built, which LFS holds.
	pointer := s.Show(t, "main", "creatives/tile/test.tile/de/tile_test_tile_de_v1.png")
	_, oid, _ := strings.Cut(pointer, "oid sha256:")
	oid, _, _ = strings.Cut(oid, "\n")
	if data, ok := s.LFS(oid); !ok || !bytes.HasPrefix(data, []byte("\x89PNG")) {
		t.Fatalf("LFS does not hold the tile of pointer %q", pointer)
	}
	if manifest := s.Show(t, "main", "creatives/tile/test.tile/de/manifest.json"); !strings.Contains(manifest, `"headline": "Das Fest beginnt"`) {
		t.Errorf("manifest = %s", manifest)
	}

	// orc added the credential to the repository's requests; uploads went
	// with the LFS server's own authorization.
	repoAuth, lfsAuth := s.Auth()
	for _, auth := range repoAuth {
		if auth != "Basic "+gittest.Credential {
			t.Errorf("repository request with Authorization %q", auth)
		}
	}
	for _, auth := range lfsAuth {
		if !strings.HasPrefix(auth, "RemoteAuth ") {
			t.Errorf("LFS request with Authorization %q", auth)
		}
	}

	// New German copy publishes a new version of the German tile in place.
	write(t, root, "copy.yaml", strings.Replace(copyDoc, "Das Fest beginnt", "Das Fest ist da", 1))
	mustOrc(t, "build", "--yes", root)
	out = mustOrc(t, "publish", "--yes", root)
	if !strings.Contains(out, "0 published, 1 updated") {
		t.Fatalf("second publish:\n%s", out)
	}
	files := s.Files(t, "main")
	if !slices.Contains(files, "creatives/tile/test.tile/de/tile_test_tile_de_v2.png") || slices.Contains(files, "creatives/tile/test.tile/de/tile_test_tile_de_v1.png") {
		t.Errorf("files after the change = %v", files)
	}

	// Removing the deliverable retires both tiles.
	write(t, root, "deliverables.yaml", "# removed\n")
	out = mustOrc(t, "publish", "--yes", root)
	if !strings.Contains(out, "2 retired") {
		t.Fatalf("retiring publish:\n%s", out)
	}
	if files := s.Files(t, "main"); len(files) != 0 {
		t.Errorf("files after retiring = %v", files)
	}
	gittest.Git(t, s.Dir, "fsck", "--strict")
}
