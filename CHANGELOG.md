# Changelog

All notable changes to this project are documented in this file.

The format follows [Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and the project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html). Before 1.0, minor versions may contain breaking changes.

## [Unreleased]

### Added

- Task domain rules: the seven task states, the transition table with human-only moves and required reasons, and the expected-revision rule (`internal/task`), with the domain error kinds (`internal/platform/errs`).
- Architecture documentation and the first architecture decision records (`architecture/`).
- Contributor guide, governance, security policy and code of conduct.
- `cohivela doctor`: checks configuration and database reachability, with stable exit codes.
- Local development environment: PostgreSQL 18 via Docker Compose and a Makefile.
