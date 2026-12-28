# Changelog

All notable changes to Corpova are listed here. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/).

## 2026-12-28

### Added

- Retraction notices, expressions of concern, corrections and replies are marked "Notice, not a study" or "Reply, not a study" with the reason, and counted next to the retracted works. The CSV, Excel, JSON and BibTeX exports and the MCP results carry the reason too.

### Changed

- The bundled search tool is updated: it keeps notices and replies out of the score, and no longer reads an open-question title as a finding.
- The AI no longer receives retracted papers, or notices and replies about other papers, as studies.

### Fixed

- A work left out of the score no longer shows "confidence 0.00", and the exports leave that value empty.
- An unflagged copy of a retracted paper shows on its card and in BibTeX why it was left out.

## 2026-12-27

### Changed

- The bundled search tool is updated: it reads a study's stance from its reported conclusions and results, and keeps the conclusion when a long abstract is shortened.

## 2026-12-25

### Added

- Gemini Helium can be selected. Gemini 4 Hydrogen stays the default, because Helium answered only 1 of 10 test requests.

### Changed

- Claude Sonnet 5.6 is the default Anthropic model. Opus 5.6 replaces Opus 5.5 in the list.
- `DEPLOY.md` names the current default model of every provider, and a test keeps it that way.
- When a search returns more studies than the AI can read, the AI gets the most relevant ones with a readable abstract first and repeated titles last. The page says so.
- An abstract that holds only a reference, a retraction notice, publisher page text or the title does not count as readable.

### Fixed

- Claude 5.6 requests leave out `temperature`, which these models refuse with HTTP 400.
- A study no longer shows the AI stance of another study with a similar title, and the excluded list no longer repeats one study in place of another. Studies are matched by DOI first.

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
