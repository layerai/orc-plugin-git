# ORC plugin for git

The git plugin for [ORC](https://github.com/layerai/orc), the Open Runtime for Creatives. It
publishes a project's deliverables to a branch of a git repository, with their files in
[Git LFS](https://git-lfs.com), so a game, a website or anything else built from that repository
picks up every current version, and its history shows what shipped when.

> Status: early. The plugin is a publisher.

## Use it

```yaml
# project.yaml
plugins:
  git:
    source: layerai/orc-plugin-git
    version: "~> 0.1"
    config: { url: "https://github.com/acme/creatives.git", branch: main, path: creatives }
routes:
  publish:
    "*": git
```

To send only some deliverables to the repository, route their targets (`"ios.*": git`), or set
`publish_with: git` on a deliverable.

```sh
export ORC_CREDENTIAL_GIT=$(printf 'x-access-token:%s' "$(gh auth token)" | base64)
orc init      # installs the plugin and shows what it asks for
orc publish
```

`orc init` asks you to approve what the plugin may do:

- **Hosts:** the repository's host, and the hosts its LFS server sends uploads to. For
  `github.com` those are `lfs.github.com`, `github-cloud.s3.amazonaws.com` and
  `github-cloud.githubusercontent.com`; for other servers, list them in `lfs_hosts`.
- **Credential:** `git`, sent as `Authorization: Basic <credential>`. Set it to the base64 of
  `user:token`: `x-access-token:<token>` for GitHub, `oauth2:<token>` for GitLab, your user name
  and an access token elsewhere. The token needs write access to the repository's contents.

orc adds the credential to the plugin's requests to the repository and its LFS API itself; the
plugin never sees it. Uploads to the LFS server's storage carry the short-lived authorization
the LFS API hands out, never the credential.

| Setting | Default | What it is |
| --- | --- | --- |
| `url` | (required) | The repository's HTTPS URL, as `git clone` takes it |
| `branch` | `main` | The branch to commit to; the first publish creates it |
| `path` | `creatives` | The directory publications go into |
| `author_name`, `author_email` | `orc`, `orc@localhost` | Who the commits are by |
| `lfs_hosts` | | More hosts the LFS server sends uploads to |

## What it publishes

Each deliverable instance gets a directory, laid out as orc's own export lays out `dist/`:
`deliverable.ua_video[meta.reels,de,reward]` goes to `creatives/ua_video/meta.reels/de/reward/`,
holding

- its files, named with its creative name: `ff_ua_video_meta_de_reward_v2.mp4`, or `..._v2_1.png`,
  `..._v2_2.png` and on when there are several. Each is a Git LFS file: orc streams it from its
  store to the LFS server, and the commit holds its pointer;
- a `manifest.json` with the deliverable, its hash, creative name, target, axes, labels, text and
  files, as in orc's export;
- a `.gitattributes` that marks the files as LFS files, so a clone with `git lfs` installed checks
  out the media itself.

Every publication is one commit on the branch (`orc: publish ff_ua_video_meta_de_reward_v2`),
made on top of whatever the branch holds, so the repository can hold other files and other people
can push to it. When the branch moves while the plugin pushes, it commits again on the new tip.
A new version of a deliverable replaces its directory in place; a deliverable that leaves the
project, or whose `expires_with` date passes, is removed in a commit of its own. The plugin never
changes anything outside `path`.

## How it works

A plugin runs in orc's WebAssembly sandbox: it cannot run `git`, read files or open connections,
and it never reads the bytes of what it publishes. So it speaks git's smart HTTP protocol itself,
through orc:

1. It asks the LFS batch API where to upload each file, and orc streams the file there.
2. It reads the branch's tip with `git-receive-pack`'s advertisement, then fetches only the commit
   and the trees on the way to the directory it changes, using protocol v2 with
   `filter tree:0`, so the size of the repository does not matter.
3. It writes the new blobs, trees and commit into a pack and pushes it with `git-receive-pack`.

The host must serve Git LFS and let clients fetch single objects with a filter, as partial clones
do. GitHub and GitLab do both; for a server of your own, set `uploadpack.allowFilter` and
`uploadpack.allowAnySHA1InWant`. Repositories with SHA-256 object names are not supported.

## Develop

```sh
go test ./...        # unit tests, and an end-to-end test of orc publishing to a local repository
GOOS=wasip1 GOARCH=wasm go build -buildmode=c-shared -o plugin.wasm .
```

The tests serve a bare repository with `git http-backend` behind a fake LFS server, so they need
`git` on the `PATH`. Point a project at a build with `path:` instead of `source:` to try it:

```yaml
plugins:
  git: { path: ../orc-plugin-git/plugin.wasm, config: { url: "https://github.com/acme/creatives.git" } }
```

## License

[Apache License 2.0](LICENSE).
