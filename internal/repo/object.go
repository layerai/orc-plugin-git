package repo

import (
	"bytes"
	"crypto/sha1" //nolint:gosec // git names objects by SHA-1.
	"encoding/hex"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
)

// zeroID is the ID git uses for a ref that does not exist.
const zeroID = "0000000000000000000000000000000000000000"

// Object types, as numbered in a pack.
const (
	typeCommit   = 1
	typeTree     = 2
	typeBlob     = 3
	typeTag      = 4
	typeOfsDelta = 6
	typeRefDelta = 7
)

var typeNames = map[int]string{typeCommit: "commit", typeTree: "tree", typeBlob: "blob", typeTag: "tag"}

// object is a git object: its type and content.
type object struct {
	typ  int
	data []byte
}

// id is the object's name: the SHA-1 of its header and content.
func (o object) id() string {
	h := sha1.New() //nolint:gosec // git names objects by SHA-1.
	fmt.Fprintf(h, "%s %d\x00", typeNames[o.typ], len(o.data))
	h.Write(o.data)
	return hex.EncodeToString(h.Sum(nil))
}

// Tree entry modes.
const (
	modeTree = "40000"
	modeBlob = "100644"
)

// entry is one entry of a tree.
type entry struct {
	mode string
	name string
	id   string
}

func (e entry) isTree() bool { return e.mode == modeTree }

// parseTree reads a tree's entries.
func parseTree(data []byte) ([]entry, error) {
	var entries []entry
	for len(data) > 0 {
		sp := bytes.IndexByte(data, ' ')
		nul := bytes.IndexByte(data, 0)
		if sp < 0 || nul < sp || len(data) < nul+21 {
			return nil, fmt.Errorf("a malformed tree")
		}
		entries = append(entries, entry{mode: string(data[:sp]), name: string(data[sp+1 : nul]), id: hex.EncodeToString(data[nul+1 : nul+21])})
		data = data[nul+21:]
	}
	return entries, nil
}

// encodeTree writes a tree, its entries in git's order: by name, with a
// tree's name compared as if it ended in a slash.
func encodeTree(entries []entry) object {
	sorted := slices.Clone(entries)
	key := func(e entry) string {
		if e.isTree() {
			return e.name + "/"
		}
		return e.name
	}
	slices.SortFunc(sorted, func(a, b entry) int { return strings.Compare(key(a), key(b)) })

	var b bytes.Buffer
	for _, e := range sorted {
		raw, _ := hex.DecodeString(e.id)
		b.WriteString(e.mode + " " + e.name + "\x00")
		b.Write(raw)
	}
	return object{typ: typeTree, data: b.Bytes()}
}

// commitTree reads the tree a commit points at.
func commitTree(data []byte) (string, error) {
	line, _, _ := bytes.Cut(data, []byte("\n"))
	tree, ok := bytes.CutPrefix(line, []byte("tree "))
	if !ok || len(tree) != 40 {
		return "", fmt.Errorf("a malformed commit")
	}
	return string(tree), nil
}

// Signature is who made a commit.
type Signature struct {
	Name  string
	Email string
}

func (s Signature) at(when time.Time) string {
	return fmt.Sprintf("%s <%s> %s +0000", s.Name, s.Email, strconv.FormatInt(when.Unix(), 10))
}

// encodeCommit writes a commit of tree on parent, which is empty for the
// first commit of a branch.
func encodeCommit(tree, parent string, who Signature, when time.Time, message string) object {
	var b strings.Builder
	b.WriteString("tree " + tree + "\n")
	if parent != "" {
		b.WriteString("parent " + parent + "\n")
	}
	b.WriteString("author " + who.at(when) + "\n")
	b.WriteString("committer " + who.at(when) + "\n\n")
	b.WriteString(strings.TrimRight(message, "\n") + "\n")
	return object{typ: typeCommit, data: []byte(b.String())}
}

// lfsPointer is the file git keeps in place of one stored in LFS.
func lfsPointer(oid string, size int64) object {
	return object{typ: typeBlob, data: fmt.Appendf(nil, "version https://git-lfs.github.com/spec/v1\noid sha256:%s\nsize %d\n", oid, size)}
}
