# Changelog

All notable changes to Corpova are listed here. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/).

## 2026-12-23

### Changed

- The scientific-consensus CLI is built from upstream commit dfbdc48, which updates golang.org/x/net to v0.64.0.

### Fixed

- The CLI gets the path of its config file again, so OpenAlex requests use the configured key instead of the shared anonymous quota.

## 2026-12-22

### Changed

- Corpova is free. AI synthesis runs only with your own API key; without a key you get the heuristic result.
- The daily limit message says when the limit resets and no longer mentions plans.
- Other refused requests show the server's message under "Not available".

### Fixed

- The image build no longer reuses a cached package layer, so security fixes such as busybox 1.37.0-r35 are installed.

### Removed

- The server-side trial key and the note that named its model.
- The model restriction and its "Model not included" message.
