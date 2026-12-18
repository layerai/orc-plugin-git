//go:build wasip1

// Command orc-plugin-git is the ORC plugin for git. It publishes
// deliverables to a branch of a git repository over git's smart HTTP
// protocol, with their files in Git LFS, sending every request through orc,
// which enforces the hosts, adds the credential the user approved, and
// streams the files from its store.
//
//	GOOS=wasip1 GOARCH=wasm go build -buildmode=c-shared -o plugin.wasm .
package main

import (
	"encoding/json"
	"errors"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/layerai/orc/sdk"

	"github.com/layerai/orc-plugin-git/internal/repo"
)

// Version is this plugin's version.
const Version = "0.0.0" // x-release-please-version

// knownLFSHosts are the hosts a hosting service sends LFS uploads to, asked
// for along with the repository's host.
var knownLFSHosts = map[string][]string{
	"github.com": {"lfs.github.com", "github-cloud.s3.amazonaws.com", "github-cloud.githubusercontent.com"},
}

func init() {
	sdk.Register(sdk.Plugin{
		Description: sdk.Description{
			Name:      "git",
			Version:   Version,
			Types:     []string{"publisher"},
			Publisher: &sdk.PublisherInfo{Targets: []string{"*"}},
			Permissions: sdk.Permissions{
				Credentials: []sdk.Credential{{
					Name:        repo.Credential,
					Description: "HTTP basic auth for the repository: base64 of user:token, such as x-access-token:<a GitHub token>",
					Header:      "Authorization",
					Prefix:      "Basic ",
				}},
			},
			Config: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"url":          map[string]any{"type": "string", "description": "The repository's HTTPS URL, as git clones it"},
					"branch":       map[string]any{"type": "string", "description": "The branch to commit to (default main)"},
					"path":         map[string]any{"type": "string", "description": "The directory publications go into (default creatives)"},
					"author_name":  map[string]any{"type": "string", "description": "The name commits are made by (default orc)"},
					"author_email": map[string]any{"type": "string", "description": "The email commits are made by"},
					"lfs_hosts":    map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "More hosts the LFS server sends uploads to"},
				},
				"required": []string{"url"},
			},
		},
		Describe:  describe,
		Publisher: publisher{},
	})
}

func main() {}

// describe asks for the repository's host, and the hosts its LFS server
// sends uploads to.
func describe(d *sdk.Description) error {
	raw, _ := sdk.Config("url")
	u, err := url.Parse(raw)
	if raw == "" || err != nil || u.Hostname() == "" {
		return nil // Publish says what is wrong.
	}
	host := strings.ToLower(u.Hostname())
	d.Permissions.Hosts = append(d.Permissions.Hosts, host)
	d.Permissions.Hosts = append(d.Permissions.Hosts, knownLFSHosts[host]...)

	if extra, ok := sdk.Config("lfs_hosts"); ok && extra != "" {
		var hosts []string
		if err := json.Unmarshal([]byte(extra), &hosts); err != nil {
			hosts = strings.Split(extra, ",")
		}
		for _, h := range hosts {
			if h = strings.TrimSpace(h); h != "" {
				d.Permissions.Hosts = append(d.Permissions.Hosts, h)
			}
		}
	}

	slices.Sort(d.Permissions.Hosts)
	d.Permissions.Hosts = slices.Compact(d.Permissions.Hosts)
	return nil
}

type publisher struct{}

func newClient() *repo.Client {
	config := func(key, fallback string) string {
		if v, ok := sdk.Config(key); ok && v != "" {
			return v
		}
		return fallback
	}

	return &repo.Client{
		Do:     do,
		URL:    config("url", ""),
		Branch: config("branch", repo.DefaultBranch),
		Path:   config("path", repo.DefaultPath),
		Author: repo.Signature{Name: config("author_name", "orc"), Email: config("author_email", "orc@localhost")},
		Sleep:  time.Sleep,
		Log:    sdk.Log,
	}
}

func (publisher) Publish(req sdk.PublishRequest) (*sdk.PublishSubmission, error) {
	var in repo.Request
	if err := convert(req, &in); err != nil {
		return nil, err
	}

	pub, err := newClient().Publish(in)
	if err != nil {
		return nil, toSDK(err)
	}

	return &sdk.PublishSubmission{Published: &sdk.Published{ExternalID: pub.ExternalID, URL: pub.URL}}, nil
}

// Poll is never called: a publication is done once it is pushed.
func (publisher) Poll(job string) (*sdk.PublishStatus, error) {
	return nil, sdk.Errorf(sdk.CodeNotFound, "the git publisher has no job %s", job)
}

func (publisher) Retire(req sdk.RetireRequest) error {
	return toSDK(newClient().Retire(req.Deliverable, req.ExternalID))
}

// do sends a request through orc_http.
func do(req repo.HTTPRequest) (*repo.HTTPResponse, error) {
	resp, err := sdk.HTTP(sdk.HTTPRequest{
		Method: req.Method, URL: req.URL, Headers: req.Headers, Body: req.Body, BodyRef: req.BodyRef, Credential: req.Credential,
	})
	if err != nil {
		return nil, err
	}

	return &repo.HTTPResponse{Status: resp.Status, Headers: resp.Headers, Body: resp.Body}, nil
}

// convert copies an SDK value into the repo package's type of the same JSON
// form.
func convert(from, to any) error {
	data, err := json.Marshal(from)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(data, to); err != nil {
		return sdk.Errorf(sdk.CodeInternal, "reading the request: %v", err)
	}

	return nil
}

// toSDK keeps the code of the plugin's errors, and passes orc's own errors
// through.
func toSDK(err error) error {
	if err == nil {
		return nil
	}

	var e *repo.Error
	if errors.As(err, &e) {
		return &sdk.Error{Code: e.Code, Message: e.Message, Retryable: e.Retryable, RetryAfterMS: e.RetryAfterMS}
	}

	return err
}
