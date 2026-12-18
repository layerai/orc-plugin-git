# Contributing to the ORC plugin for git

This repository follows the [ORC contributing guide](https://github.com/layerai/orc/blob/main/CONTRIBUTING.md):
the same Code of Conduct, pull request process and [DCO](https://developercertificate.org/) sign-off
(`git commit -s`). What is specific here:

- The plugin speaks git's smart HTTP protocol and the Git LFS batch API itself, through orc's
  host functions: it cannot run `git`. Keep it to what any git host serves, with no host's own
  API.
- The end-to-end tests push to a local `git http-backend`, so they need `git` on the `PATH`. Never
  commit tokens or test accounts.
- Problems with your git host go to its support; problems with this plugin go to this
  repository's issues.

## License

By contributing, you agree that your contributions are licensed under the [Apache License 2.0](LICENSE).
