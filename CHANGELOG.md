# Changelog

All notable changes to this project will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.0.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [1.2.0] - 2026-12-31

### Added
- `ErrUnavailable`, `ErrExpired` and `ErrDisabled` for `Server.Authenticate`, answered with `UNAVAILABLE`, `EXPIRED` and `CONTACTADMIN`.
- `Server.MaxAppend` limits new messages apart from `MaxBytes`, so that a lowered limit does not hide larger messages stored before.

### Changed
- Return `ErrDenied` from `Server.Authenticate` for wrong credentials. An error the package does not know is now a temporary failure, not a wrong password.

### Fixed
- A storage failure during login is answered with `NO [UNAVAILABLE]`, and `ErrLimit` with `NO [LIMIT]`. Both used to look like a wrong password.

## [1.1.2] - 2026-12-31

One damaged line in a message header, or a missing blank line after it, no longer hides every field. ENVELOPE, BODYSTRUCTURE, SEARCH, SORT and THREAD use the fields that can be read; the header itself is still returned unchanged.

## [1.1.1] - 2026-12-29

### Fixed
- A UID repeated in a selection long enough to be split is acted on once. It used to reach two commands: `Copy` made two copies of the message, and `Fetch` failed with `ErrConflict` and closed the connection.

## [1.1.0] - 2026-12-29

### Added
- `APPENDLIMIT` capability and STATUS item with the configured message size limit.
- Client `Fetch`, `StoreFlags`, `Copy` and `Expunge` split a long UID selection into several commands.

### Changed
- An oversized synchronizing literal is answered with a tagged `NO [TOOBIG]` or `NO [LIMIT]` and the session continues.
- Shutdown sends `BYE Server shutting down` and gives a running command five seconds to finish.
- The login phase is limited to three minutes in total.
- Metadata FETCH rows, header reads and date searches allocate far less memory.

### Fixed
- `Serve` no longer stops for good after a passing accept failure.
- An idle timeout now delivers `BYE Autologout` instead of closing without a reason.
- BODYSTRUCTURE no longer sends eight-bit transfer encoding or language values to a session without UTF8=ACCEPT.
- A client request that cannot be encoded no longer closes the connection.
- Client `Fetch` accepts a message body sent as a quoted string.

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
