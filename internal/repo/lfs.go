package repo

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
)

const lfsMediaType = "application/vnd.git-lfs+json"

// lfsObject is an object in a batch request or reply.
type lfsObject struct {
	OID     string               `json:"oid"`
	Size    int64                `json:"size"`
	Actions map[string]lfsAction `json:"actions,omitempty"`
	Error   *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

type lfsAction struct {
	Href   string            `json:"href"`
	Header map[string]string `json:"header,omitempty"`
}

// uploadLFS puts stored files into the repository's LFS store with the
// batch API's basic transfer. orc streams each file from its store; the
// plugin never reads one. Files the store holds already are skipped.
func (r *remote) uploadLFS(ref string, files []File) error {
	objects := make([]lfsObject, 0, len(files))
	for _, f := range files {
		oid, ok := strings.CutPrefix(f.Ref, "sha256:")
		if !ok {
			return errorf(CodeInvalidInput, "%s is not a SHA-256 store reference, which LFS needs", f.Ref)
		}
		objects = append(objects, lfsObject{OID: oid, Size: f.Size})
	}

	req := map[string]any{"operation": "upload", "transfers": []string{"basic"}, "ref": map[string]string{"name": ref}, "objects": objects, "hash_algo": "sha256"}
	body, err := json.Marshal(req)
	if err != nil {
		return err
	}

	doing := "starting the LFS upload"
	resp, err := r.do(HTTPRequest{
		Method:     http.MethodPost,
		URL:        lfsURL(r.url) + "/objects/batch",
		Headers:    map[string]string{"Accept": lfsMediaType, "Content-Type": lfsMediaType},
		Body:       body,
		Credential: r.credential,
	})
	if err != nil {
		return err
	}
	if resp.Status < 200 || resp.Status > 299 {
		e := statusError(doing, resp, " (check the git credential: ORC_CREDENTIAL_GIT)")
		if resp.Status == http.StatusNotFound {
			e.Message += "; the repository's host may not serve Git LFS"
		}
		return e
	}

	var reply struct {
		Transfer string      `json:"transfer"`
		Objects  []lfsObject `json:"objects"`
	}
	if err := json.Unmarshal(resp.Body, &reply); err != nil {
		return errorf(CodeUnavailable, "%s: reading the reply: %v", doing, err)
	}
	if reply.Transfer != "" && reply.Transfer != "basic" {
		return errorf(CodeUnavailable, "%s: the server chose the %s transfer; the plugin speaks basic only", doing, reply.Transfer)
	}

	sizes := map[string]int64{}
	for _, o := range objects {
		sizes[o.OID] = o.Size
	}

	for _, o := range reply.Objects {
		if o.Error != nil {
			code := CodeRejected
			if o.Error.Code == http.StatusRequestEntityTooLarge || o.Error.Code == http.StatusInsufficientStorage {
				code = CodeTooLarge
			}
			return errorf(code, "uploading %s to LFS: %s", o.OID, o.Error.Message)
		}

		upload, ok := o.Actions["upload"]
		if !ok {
			continue // the store has it
		}
		if err := r.lfsRequest(http.MethodPut, upload, "sha256:"+o.OID, nil, "uploading "+o.OID+" to LFS"); err != nil {
			return err
		}

		if verify, ok := o.Actions["verify"]; ok {
			body, _ := json.Marshal(lfsObject{OID: o.OID, Size: sizes[o.OID]})
			if err := r.lfsRequest(http.MethodPost, verify, "", body, "verifying "+o.OID+" in LFS"); err != nil {
				return err
			}
		}
	}

	return nil
}

// lfsRequest follows an action the batch API returned: its URL, with its
// headers. The git credential goes only to the repository's own host, and
// only when the action brings no authorization of its own.
func (r *remote) lfsRequest(method string, action lfsAction, bodyRef string, body []byte, doing string) error {
	headers := map[string]string{}
	for k, v := range action.Header {
		headers[k] = v
	}

	req := HTTPRequest{Method: method, URL: action.Href, Headers: headers, Body: body, BodyRef: bodyRef}
	if bodyRef != "" {
		if !hasHeader(headers, "Content-Type") {
			headers["Content-Type"] = "application/octet-stream"
		}
	} else {
		headers["Content-Type"] = lfsMediaType
		headers["Accept"] = lfsMediaType
	}
	if !hasHeader(headers, "Authorization") && sameHost(action.Href, r.url) {
		req.Credential = r.credential
	}

	resp, err := r.do(req)
	if err != nil {
		return err
	}
	if resp.Status < 200 || resp.Status > 299 {
		return statusError(doing, resp, "")
	}
	return nil
}

func hasHeader(headers map[string]string, name string) bool {
	for k := range headers {
		if strings.EqualFold(k, name) {
			return true
		}
	}
	return false
}

func sameHost(a, b string) bool {
	ua, err1 := url.Parse(a)
	ub, err2 := url.Parse(b)
	return err1 == nil && err2 == nil && strings.EqualFold(ua.Host, ub.Host)
}

// lfsURL is the repository's LFS endpoint, as Git LFS finds it by default:
// the repository's URL, ending in .git, then /info/lfs.
func lfsURL(repo string) string {
	if !strings.HasSuffix(repo, ".git") {
		repo += ".git"
	}
	return repo + "/info/lfs"
}
