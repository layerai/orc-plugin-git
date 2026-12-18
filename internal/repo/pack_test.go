package repo

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func writeFile(dir, name, content string) error {
	return os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644)
}

// The plugin's objects have the names git gives them.
func TestObjectIDsMatchGit(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	blob := object{typ: typeBlob, data: []byte("hello\n")}
	cmd := exec.Command("git", "hash-object", "--stdin")
	cmd.Stdin = strings.NewReader("hello\n")
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(string(out)); got != blob.id() {
		t.Errorf("blob id = %s, git says %s", blob.id(), got)
	}
}

// A tree sorts a directory as if its name ended in a slash: "a.txt" comes
// before the directory "a", and "a" before "a0".
func TestTreeOrder(t *testing.T) {
	tree := encodeTree([]entry{
		{mode: modeBlob, name: "a0", id: zeroID},
		{mode: modeTree, name: "a", id: zeroID},
		{mode: modeBlob, name: "a.txt", id: zeroID},
	})
	entries, err := parseTree(tree.data)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.name)
	}
	if got := strings.Join(names, " "); got != "a.txt a a0" {
		t.Errorf("order = %s", got)
	}
}

// A pack the plugin writes reads back, and git accepts it.
func TestPackRoundTrip(t *testing.T) {
	big := object{typ: typeBlob, data: bytes.Repeat([]byte("0123456789"), 1000)}
	objects := []object{{typ: typeBlob, data: []byte("small")}, big, encodeTree([]entry{{mode: modeBlob, name: "big", id: big.id()}})}

	read, err := readPack(writePack(objects))
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range objects {
		if got, ok := read[o.id()]; !ok || !bytes.Equal(got.data, o.data) || got.typ != o.typ {
			t.Errorf("%s did not read back", o.id())
		}
	}

	if _, err := exec.LookPath("git"); err != nil {
		return
	}
	dir := t.TempDir()
	if out, err := exec.Command("git", "init", "--quiet", "--bare", dir).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	cmd := exec.Command("git", "index-pack", "--stdin", "--strict")
	cmd.Dir = dir
	cmd.Stdin = bytes.NewReader(writePack(objects))
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Errorf("git index-pack: %v: %s", err, out)
	}
}

// A delta copies from its base and inserts new bytes.
func TestApplyDelta(t *testing.T) {
	base := []byte("the quick brown fox")
	// Source size 19, target size 13; copy 10 bytes from offset 4
	// ("quick brow"), then insert "n!x".
	delta := []byte{19, 13, 0x80 | 0x01 | 0x10, 4, 10, 3, 'n', '!', 'x'}
	got, err := applyDelta(base, delta)
	if err != nil || string(got) != "quick brown!x" {
		t.Errorf("applyDelta = %q, %v", got, err)
	}
}

func TestPktReader(t *testing.T) {
	r := &pktReader{rest: append(append(pkt("hello\n"), []byte(delimPkt+flushPkt)...), pkt("ERR no such ref")...)}
	if kind, line, err := r.next(); err != nil || kind != pktData || string(line) != "hello\n" {
		t.Errorf("first = %v %q %v", kind, line, err)
	}
	if kind, _, _ := r.next(); kind != pktDelim {
		t.Errorf("second = %v", kind)
	}
	if kind, _, _ := r.next(); kind != pktFlush {
		t.Errorf("third = %v", kind)
	}
	if _, _, err := r.next(); err == nil || !strings.Contains(err.Error(), "no such ref") {
		t.Errorf("ERR = %v", err)
	}
}
