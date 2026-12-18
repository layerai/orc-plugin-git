package repo

import (
	"bytes"
	"errors"
	"net/http"
	"strings"
)

// Agent is how the plugin introduces itself to git servers.
const Agent = "orc-plugin-git"

// remote talks git's smart HTTP protocol to one repository.
type remote struct {
	do         Doer
	url        string
	credential string
}

// errConflict is a push that lost a race: the branch moved since it was read.
var errConflict = errors.New("the branch moved")

// refs reads the repository's refs and the receive-pack capabilities, as a
// push begins.
func (r *remote) refs() (map[string]string, error) {
	resp, err := r.send(http.MethodGet, r.url+"/info/refs?service=git-receive-pack", nil, nil, "reading the refs")
	if err != nil {
		return nil, err
	}

	refs := map[string]string{}
	pr := &pktReader{rest: resp}
	first := true
	for len(pr.rest) > 0 {
		kind, line, err := pr.next()
		if err != nil {
			return nil, errorf(CodeUnavailable, "reading the refs: %v", err)
		}
		if kind != pktData {
			continue
		}
		if bytes.HasPrefix(line, []byte("# service=")) {
			continue
		}

		line = bytes.TrimSuffix(line, []byte("\n"))
		text, caps, _ := strings.Cut(string(line), "\x00")
		if first {
			first = false
			for c := range strings.FieldsSeq(caps) {
				if format, ok := strings.CutPrefix(c, "object-format="); ok && format != "sha1" {
					return nil, errorf(CodeInvalidInput, "the repository uses %s object names; the plugin writes SHA-1 objects only", format)
				}
			}
		}
		id, name, ok := strings.Cut(text, " ")
		if ok && len(id) == 40 && name != "capabilities^{}" {
			refs[name] = id
		}
	}
	if first {
		return nil, errorf(CodeUnavailable, "reading the refs: the server sent none; is %s a git repository?", r.url)
	}
	return refs, nil
}

// fetch reads one object: a commit without its history or tree, or a tree
// without what it holds, asked for with protocol v2 and a filter, so a big
// repository costs no more than a small one.
func (r *remote) fetch(id string, commit bool) (object, error) {
	var body bytes.Buffer
	body.Write(pkt("command=fetch\n"))
	body.Write(pkt("agent=" + Agent + "\n"))
	body.WriteString(delimPkt)
	body.Write(pkt("no-progress\n"))
	body.Write(pkt("ofs-delta\n"))
	body.Write(pkt("want " + id + "\n"))
	if commit {
		body.Write(pkt("deepen 1\n"))
	}
	body.Write(pkt("filter tree:0\n"))
	body.Write(pkt("done\n"))
	body.WriteString(flushPkt)

	doing := "reading " + id
	resp, err := r.send(http.MethodPost, r.url+"/git-upload-pack", body.Bytes(), map[string]string{
		"Content-Type": "application/x-git-upload-pack-request",
		"Accept":       "application/x-git-upload-pack-result",
		"Git-Protocol": "version=2",
	}, doing)
	if err != nil {
		return object{}, err
	}

	var pack bytes.Buffer
	pr := &pktReader{rest: resp}
	inPack := false
	for len(pr.rest) > 0 {
		kind, line, err := pr.next()
		if err != nil {
			return object{}, errorf(CodeUnavailable, "%s: %v", doing, err)
		}
		switch {
		case kind == pktFlush:
			pr.rest = nil
		case kind != pktData || len(line) == 0:
		case inPack:
			switch line[0] {
			case 1:
				pack.Write(line[1:])
			case 3:
				return object{}, errorf(CodeUnavailable, "%s: the server said: %s", doing, bytes.TrimSpace(line[1:]))
			}
		case string(line) == "packfile\n":
			inPack = true
		}
	}

	objects, err := readPack(pack.Bytes())
	if err != nil {
		return object{}, errorf(CodeUnavailable, "%s: %v", doing, err)
	}
	o, ok := objects[id]
	if !ok {
		return object{}, errorf(CodeUnavailable, "%s: the server sent another object; it needs uploadpack.allowFilter and to allow wanting any object it holds", doing)
	}
	return o, nil
}

// push moves ref from old to new, sending the objects new needs. A push that
// finds the branch moved returns errConflict.
func (r *remote) push(ref, old, new string, objects []object) error {
	if old == "" {
		old = zeroID
	}

	var body bytes.Buffer
	body.Write(pkt(old + " " + new + " " + ref + "\x00 report-status agent=" + Agent + "\n"))
	body.WriteString(flushPkt)
	body.Write(writePack(objects))

	doing := "pushing to " + ref
	resp, err := r.send(http.MethodPost, r.url+"/git-receive-pack", body.Bytes(), map[string]string{
		"Content-Type": "application/x-git-receive-pack-request",
		"Accept":       "application/x-git-receive-pack-result",
	}, doing)
	if err != nil {
		return err
	}

	pr := &pktReader{rest: resp}
	for len(pr.rest) > 0 {
		kind, line, err := pr.next()
		if err != nil {
			return errorf(CodeUnavailable, "%s: %v", doing, err)
		}
		if kind == pktFlush {
			break
		}
		text := strings.TrimSuffix(string(line), "\n")
		switch {
		case strings.HasPrefix(text, "unpack ") && text != "unpack ok":
			return errorf(CodeUnavailable, "%s: the server could not unpack: %s", doing, strings.TrimPrefix(text, "unpack "))
		case strings.HasPrefix(text, "ng "):
			reason := strings.TrimPrefix(strings.TrimPrefix(text, "ng "+ref), " ")
			for _, moved := range []string{"fetch first", "non-fast-forward", "stale info", "failed to lock", "cannot lock", "incorrect old value"} {
				if strings.Contains(reason, moved) {
					return errConflict
				}
			}
			return errorf(CodeRejected, "%s: the server refused it: %s", doing, reason)
		case text == "ok "+ref:
			return nil
		}
	}

	return errorf(CodeUnavailable, "%s: the server did not report the result", doing)
}

func (r *remote) send(method, url string, body []byte, headers map[string]string, doing string) ([]byte, error) {
	resp, err := r.do(HTTPRequest{Method: method, URL: url, Headers: headers, Body: body, Credential: r.credential})
	if err != nil {
		return nil, err
	}
	if resp.Status < 200 || resp.Status > 299 {
		return nil, statusError(doing, resp, " (check the git credential: ORC_CREDENTIAL_GIT)")
	}
	return resp.Body, nil
}

// statusError turns a failed reply into an error orc understands.
func statusError(doing string, resp *HTTPResponse, credentialHint string) *Error {
	e := errorf(CodeUnavailable, "%s: the server returned %d: %s", doing, resp.Status, snippet(resp.Body))
	switch {
	case resp.Status == http.StatusUnauthorized:
		e.Code = CodeUnauthorized
		e.Message += credentialHint
	case resp.Status == http.StatusForbidden:
		e.Code = CodeForbidden
		e.Message += credentialHint
	case resp.Status == http.StatusNotFound:
		e.Code = CodeNotFound
	case resp.Status == http.StatusRequestEntityTooLarge:
		e.Code = CodeTooLarge
	case resp.Status == http.StatusTooManyRequests:
		e.Code, e.Retryable = CodeRateLimited, true
	case resp.Status == http.StatusBadRequest, resp.Status == http.StatusUnprocessableEntity:
		e.Code = CodeInvalidInput
	case resp.Status >= 500:
		e.Retryable = true
	}
	return e
}
