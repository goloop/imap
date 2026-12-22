# Changelog

## [Unreleased]

- Add a server command observer with fixed names, statuses and processing times.

- Add optional CONDSTORE and QRESYNC (RFC 7162), including conditional flag updates, MODSEQ search and bounded resynchronization.

- Page SEARCH and UID FETCH results with PARTIAL (RFC 9394). Support ESORT return options, sorted pages and saved UIDs.

- Support SORT, SORT=DISPLAY, THREAD=REFERENCES and THREAD=ORDEREDSUBJECT with Server.BaseSubject.
- Apply I18NLEVEL=1 to header and body searches. Match across UTF-8 stream boundaries and fall back to octets for an unknown character set.

- Add UnicodeCasemap for i;unicode-casemap collation (RFC 5051).

- Add optional HeaderStore reads for header-only FETCH and SEARCH. Skip MIME traversal for message header conditions.

- Let the client negotiate IMAP4rev2 and mandatory STARTTLS. Bound expanded UID sets.

- Accept UTF-8 quoted search terms from IMAP4rev1 clients declaring CHARSET UTF-8.

- Negotiate IMAP4rev2 and UTF8=ACCEPT separately. Check international APPEND headers, NFC mailbox paths and UTF-8 credentials.
- Decode registered MIME character sets for SEARCH with golang.org/x/text. The module now requires Go 1.26.

- Add BINARY, BINARY.PEEK and BINARY.SIZE fetch items for leaf parts with 63-bit ranges.

- Report LIST-EXTENDED descendants, subscriptions and per-folder status including Deleted and Size.

- Support ESEARCH, SEARCHRES and 63-bit SEARCH size arguments.

IMAP client and server for Go with implicit TLS, UID-based storage, IDLE and streaming MIME section reads.
