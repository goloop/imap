# Changelog

All notable changes to this project will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.0.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [1.0.0] - 2026-12-23

First release.

### Added
- Client and server with implicit TLS, UID-based storage, IDLE and streaming MIME section reads.
- IMAP4rev1 with opt-in IMAP4rev2 and UTF8=ACCEPT, including international mailbox names and APPEND data.
- Client negotiation of IMAP4rev2 and mandatory STARTTLS, with bounded UID sets.
- SEARCH with ESEARCH, SEARCHRES, 63-bit sizes, registered MIME character sets and I18NLEVEL=1 matching.
- SORT, SORT=DISPLAY, THREAD=REFERENCES and THREAD=ORDEREDSUBJECT with `Server.BaseSubject`.
- Paged SEARCH and UID FETCH results with PARTIAL (RFC 9394) and ESORT.
- Optional CONDSTORE and QRESYNC (RFC 7162) for offline clients.
- BINARY, BINARY.PEEK and BINARY.SIZE fetch items for leaf parts.
- LIST-EXTENDED with descendants, subscriptions and per-folder status.
- Optional `HeaderStore` for header-only FETCH and SEARCH.
- `UnicodeCasemap` for i;unicode-casemap collation (RFC 5051).
- Server command observer with fixed names, statuses and processing times.
