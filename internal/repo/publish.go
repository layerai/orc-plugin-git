package repo

import (
	"encoding/json"
	"errors"
	"fmt"
	"mime"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"
)

// Credential is the name of the credential orc adds to the plugin's
// requests to the repository: HTTP basic auth.
const Credential = "git"

// Defaults for the config.
const (
	DefaultBranch = "main"
	DefaultPath   = "creatives"
)

// attempts is how many times a commit is made again on a branch that moved
// while it was being pushed.
const attempts = 5

// Client publishes into a directory of one branch of a repository.
type Client struct {
	Do Doer

	// URL is the repository's HTTPS URL, as git clones it.
	URL    string
	Branch string

	// Path is the directory publications go into.
	Path string

	Author Signature
	Now    func() time.Time
	Sleep  func(time.Duration)
	Log    func(level, message string)
}

func (c *Client) remote() *remote {
	return &remote{do: c.Do, url: strings.TrimSuffix(c.URL, "/"), credential: Credential}
}

func (c *Client) ref() string {
	return "refs/heads/" + c.Branch
}

// manifest is what goes next to the files, as orc's own export writes it.
type manifest struct {
	Deliverable string            `json:"deliverable"`
	Hash        string            `json:"hash"`
	Creative    string            `json:"creative_name,omitempty"`
	Version     int               `json:"version,omitempty"`
	Target      string            `json:"target"`
	Axes        map[string]string `json:"axes,omitempty"`
	Labels      map[string]string `json:"labels,omitempty"`
	Text        map[string]string `json:"text,omitempty"`
	Files       []manifestFile    `json:"files"`
}

type manifestFile struct {
	Name      string `json:"name"`
	Ref       string `json:"ref"`
	MediaType string `json:"media_type"`
	Size      int64  `json:"size"`
}

// Publish commits one deliverable instance to its directory, replacing what
// was there: its files, named with its creative name and stored in LFS, a
// manifest.json, and a .gitattributes that marks the files as LFS files.
func (c *Client) Publish(req Request) (*Published, error) {
	if err := c.check(); err != nil {
		return nil, err
	}
	dir, err := c.dir(req.Deliverable)
	if err != nil {
		return nil, err
	}
	if len(req.Files) == 0 {
		return nil, errorf(CodeInvalidInput, "%s has no files to publish", req.Deliverable)
	}

	r := c.remote()
	if err := r.uploadLFS(c.ref(), req.Files); err != nil {
		return nil, err
	}

	m := manifest{Deliverable: req.Deliverable, Hash: req.Hash, Creative: req.Creative, Version: req.Version, Axes: req.Axes, Labels: req.Labels, Text: req.Text, Files: []manifestFile{}}
	if req.Target != nil {
		m.Target = req.Target.ID
	}

	var objects []object
	var entries []entry
	var attributes strings.Builder
	for i, f := range req.Files {
		name := fileName(req.Creative, i, len(req.Files)) + extension(f.MediaType)
		pointer := lfsPointer(strings.TrimPrefix(f.Ref, "sha256:"), f.Size)
		objects = append(objects, pointer)
		entries = append(entries, entry{mode: modeBlob, name: name, id: pointer.id()})
		attributes.WriteString("/" + name + " filter=lfs diff=lfs merge=lfs -text\n")
		m.Files = append(m.Files, manifestFile{Name: name, Ref: f.Ref, MediaType: f.MediaType, Size: f.Size})
	}

	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return nil, err
	}
	for name, content := range map[string][]byte{"manifest.json": append(data, '\n'), ".gitattributes": []byte(attributes.String())} {
		blob := object{typ: typeBlob, data: content}
		objects = append(objects, blob)
		entries = append(entries, entry{mode: modeBlob, name: name, id: blob.id()})
	}

	tree := encodeTree(entries)
	objects = append(objects, tree)

	edits := []edit{{path: dir, entry: &entry{mode: modeTree, id: tree.id()}}}
	if req.Previous != nil && req.Previous.ExternalID != "" && req.Previous.ExternalID != dir {
		if prev, err := c.inPath(req.Previous.ExternalID); err == nil {
			edits = append(edits, edit{path: prev})
		}
	}

	name := req.Creative
	if name == "" {
		name = req.Deliverable
	}
	message := fmt.Sprintf("orc: publish %s\n\nDeliverable: %s\nHash: %s\n", name, req.Deliverable, req.Hash)
	if err := c.commit(edits, objects, message); err != nil {
		return nil, err
	}

	return &Published{ExternalID: dir, URL: c.webURL(dir)}, nil
}

// Retire removes a published directory in a commit of its own.
func (c *Client) Retire(deliverable, externalID string) error {
	if err := c.check(); err != nil {
		return err
	}
	dir, err := c.inPath(externalID)
	if err != nil {
		return err
	}

	return c.commit([]edit{{path: dir}}, nil, fmt.Sprintf("orc: retire %s\n\nDeliverable: %s\n", dir, deliverable))
}

func (c *Client) check() error {
	u, err := url.Parse(c.URL)
	if c.URL == "" || err != nil || (u.Scheme != "https" && u.Scheme != "http") {
		return errorf(CodeInvalidInput, "the plugin's config needs url: the repository's HTTPS URL, such as https://github.com/acme/creatives.git")
	}
	if u.User != nil {
		return errorf(CodeInvalidInput, "the repository URL carries credentials: remove them and set ORC_CREDENTIAL_GIT instead")
	}
	if c.Branch == "" || strings.ContainsAny(c.Branch, " ~^:?*[\\") || strings.Contains(c.Branch, "..") {
		return errorf(CodeInvalidInput, "%q is not a usable branch name", c.Branch)
	}
	return nil
}

// edit sets the entry at path, or removes it when entry is nil.
type edit struct {
	path  string
	entry *entry
}

// commit applies edits to the tip of the branch and pushes the commit. When
// the branch moves in the meantime, it starts again from the new tip.
func (c *Client) commit(edits []edit, objects []object, message string) error {
	r := c.remote()
	ref := c.ref()

	for attempt := 1; ; attempt++ {
		refs, err := r.refs()
		if err != nil {
			return err
		}

		tip := refs[ref]
		var root string
		if tip != "" {
			commit, err := r.fetch(tip, true)
			if err != nil {
				return err
			}
			if root, err = commitTree(commit.data); err != nil {
				return errorf(CodeUnavailable, "reading %s: %v", tip, err)
			}
		}

		ed := &editor{fetch: r.fetch, trees: map[string][]entry{}}
		newRoot := root
		for _, e := range edits {
			if newRoot, err = ed.edit(newRoot, strings.Split(e.path, "/"), e.entry); err != nil {
				return err
			}
		}
		if newRoot == root {
			return nil // the branch has it already
		}
		if newRoot == "" {
			empty := encodeTree(nil)
			ed.made = append(ed.made, empty)
			newRoot = empty.id()
		}

		commit := encodeCommit(newRoot, tip, c.Author, c.now(), message)
		pack := append(append(append([]object{}, objects...), ed.made...), commit)

		err = r.push(ref, tip, commit.id(), pack)
		if !errors.Is(err, errConflict) {
			return err
		}
		if attempt == attempts {
			return &Error{Code: CodeUnavailable, Message: fmt.Sprintf("%s kept moving while the plugin pushed to it", ref), Retryable: true}
		}
		c.log("info", "%s moved while pushing; committing again on the new tip", ref)
		if c.Sleep != nil {
			c.Sleep(time.Duration(attempt) * 500 * time.Millisecond)
		}
	}
}

// editor changes trees along paths, reading the trees it needs from the
// remote and keeping the ones it makes.
type editor struct {
	fetch func(id string, commit bool) (object, error)
	trees map[string][]entry
	made  []object
}

// edit returns the ID of tree id with entry set at path, or removed when
// entry is nil, or "" when that leaves the tree empty.
func (ed *editor) edit(id string, at []string, set *entry) (string, error) {
	entries, err := ed.read(id)
	if err != nil {
		return "", err
	}
	entries = append([]entry(nil), entries...)

	name := at[0]
	i := -1
	for j, e := range entries {
		if e.name == name {
			i = j
		}
	}

	var child *entry
	if len(at) == 1 {
		if set != nil {
			child = &entry{mode: set.mode, name: name, id: set.id}
		}
	} else {
		var childID string
		if i >= 0 && entries[i].isTree() {
			childID = entries[i].id
		}
		if childID == "" && set == nil {
			return id, nil // nothing to remove
		}
		newChild, err := ed.edit(childID, at[1:], set)
		if err != nil {
			return "", err
		}
		if newChild != "" {
			child = &entry{mode: modeTree, name: name, id: newChild}
		}
	}

	switch {
	case child != nil && i >= 0:
		entries[i] = *child
	case child != nil:
		entries = append(entries, *child)
	case i >= 0:
		entries = append(entries[:i], entries[i+1:]...)
	}

	if len(entries) == 0 {
		return "", nil
	}
	tree := encodeTree(entries)
	if tree.id() != id {
		ed.made = append(ed.made, tree)
	}
	return tree.id(), nil
}

func (ed *editor) read(id string) ([]entry, error) {
	if id == "" {
		return nil, nil
	}
	if entries, ok := ed.trees[id]; ok {
		return entries, nil
	}

	o, err := ed.fetch(id, false)
	if err != nil {
		return nil, err
	}
	if o.typ != typeTree {
		return nil, errorf(CodeUnavailable, "%s is not a tree", id)
	}
	entries, err := parseTree(o.data)
	if err != nil {
		return nil, errorf(CodeUnavailable, "reading %s: %v", id, err)
	}
	ed.trees[id] = entries
	return entries, nil
}

// dir is where a deliverable instance goes, as orc's own export lays it out:
// deliverable.ua_video[meta.reels,de,reward] goes to
// <path>/ua_video/meta.reels/de/reward.
func (c *Client) dir(id string) (string, error) {
	rest, ok := strings.CutPrefix(id, "deliverable.")
	if !ok {
		return "", errorf(CodeInvalidInput, "%s is not a deliverable", id)
	}

	name, values, _ := strings.Cut(rest, "[")
	parts := []string{name}
	if values != "" {
		parts = append(parts, strings.Split(strings.TrimSuffix(values, "]"), ",")...)
	}
	for _, part := range parts {
		if !usable(part) {
			return "", errorf(CodeInvalidInput, "%s cannot be published: %q is not a usable directory name", id, part)
		}
	}

	return path.Join(append([]string{c.base()}, parts...)...), nil
}

// inPath checks that a directory is one the plugin publishes, inside its
// path, so it never removes anything else.
func (c *Client) inPath(dir string) (string, error) {
	clean := path.Clean(dir)
	if !strings.HasPrefix(clean, c.base()+"/") {
		return "", errorf(CodeInvalidInput, "%s is not in %s, where the plugin publishes", dir, c.base())
	}
	for part := range strings.SplitSeq(clean, "/") {
		if !usable(part) {
			return "", errorf(CodeInvalidInput, "%s is not a usable path", dir)
		}
	}
	return clean, nil
}

func (c *Client) base() string {
	p := strings.Trim(path.Clean("/"+c.Path), "/")
	if p == "" {
		return DefaultPath
	}
	return p
}

func usable(part string) bool {
	return part != "" && part != "." && part != ".." && part != ".git" && !strings.ContainsAny(part, "/\\\x00")
}

// webURL is where a hosting service shows a directory, for the hosts whose
// layout is known.
func (c *Client) webURL(dir string) string {
	u, err := url.Parse(c.URL)
	if err != nil {
		return ""
	}
	repo := strings.TrimSuffix(strings.TrimSuffix(u.Path, "/"), ".git")

	switch strings.ToLower(u.Host) {
	case "github.com":
		return "https://github.com" + repo + "/tree/" + c.Branch + "/" + dir
	case "gitlab.com":
		return "https://gitlab.com" + repo + "/-/tree/" + c.Branch + "/" + dir
	}
	return ""
}

func (c *Client) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

func (c *Client) log(level, format string, args ...any) {
	if c.Log != nil {
		c.Log(level, fmt.Sprintf(format, args...))
	}
}

// fileName names a published file after the creative, as orc's own export
// does: ff_ua_video_v2, or ff_ua_video_v2_1 and on when there are several.
func fileName(creative string, i, files int) string {
	switch {
	case creative == "" || !usable(creative):
		return strconv.Itoa(i + 1)
	case files == 1:
		return creative
	}

	return creative + "_" + strconv.Itoa(i+1)
}

func extension(mediaType string) string {
	switch mediaType {
	case "image/png":
		return ".png"
	case "image/jpeg":
		return ".jpg"
	case "video/mp4":
		return ".mp4"
	case "video/quicktime":
		return ".mov"
	case "audio/mpeg":
		return ".mp3"
	case "audio/mp4":
		return ".m4a"
	case "audio/wave", "audio/wav":
		return ".wav"
	case "application/json":
		return ".json"
	}

	if exts, _ := mime.ExtensionsByType(mediaType); len(exts) > 0 {
		return exts[0]
	}

	return ".bin"
}
