# imap

## Server

Configure `Server.TLSConfig` with a certificate or GetCertificate. Pass a raw TCP listener to `Serve`. The package initiates TLS 1.2 or newer before the greeting. Use the optional Connect hook for connection limits and the Authenticate callback for credential checks. LOGIN and SASL PLAIN are available only inside TLS. Cancel the context to close the listener and sessions.

Each successful login must return an independent Store. Resolve access for each operation. Use ErrRevoked to end a session immediately, including during IDLE. Never log credentials, wire commands or literal data. Set TempDir to private storage with a size limit. APPEND and client FETCH may spool temporary data there. MaxBytes defaults to 25 MiB, MaxEntries to 250000 per view and MaxConnections to 100 per listener. Tune the aggregate memory and disk budget before serving large folders.

### Login errors

The error returned by Authenticate selects the reply. Its text is never
sent to the peer.

| Authenticate returns | Reply | Meaning |
|---|---|---|
| `ErrDenied`, or a nil Store without an error | `NO [AUTHENTICATIONFAILED]` | wrong user name or password |
| `ErrLimit` | `NO [LIMIT]` | too many attempts |
| `ErrExpired` | `NO [EXPIRED]` | the password was correct but has expired |
| `ErrDisabled` | `NO [CONTACTADMIN]` | the password was correct but the account is disabled |
| `ErrUnavailable` or any other error | `NO [UNAVAILABLE]` | storage failure, timeout; try again later |

Wrapped errors are recognized. Translate a "no such user" result of the
storage to ErrDenied. Return ErrExpired and ErrDisabled only after the
password has been verified, otherwise they reveal which accounts exist.
Log the cause of a storage failure in the callback: Observe reports only
NO. Every refusal counts toward the limit of five per connection. The fifth
one closes it with BYE.

A client finds the same code in `ResponseError.Code`. Ask for a new password
on AUTHENTICATIONFAILED or EXPIRED, and retry later on UNAVAILABLE.
A Store may also return ErrUnavailable from its methods.

### Limits and shutdown

The server advertises `APPENDLIMIT` with MaxAppend, which
defaults to MaxBytes, and reports the same
value for `STATUS (APPENDLIMIT)`. A command that announces a larger
message, or an oversized argument, in a synchronizing literal receives
a tagged `NO [TOOBIG]` or `NO [LIMIT]` in place of the continuation, and
the session goes on. Data sent with a non-synchronizing literal cannot be
skipped, so that session ends with BYE.

A connection has one minute for each command before login and three
minutes for the login phase as a whole. An authenticated session may
wait 31 minutes. An expired wait ends with `BYE Autologout`.

When the Serve context is cancelled, a session waiting for a command
receives `BYE Server shutting down` at once. A running command, IDLE
included, sees its context cancelled and has five seconds to return
before the connection closes. Serve retries a passing accept failure,
such as descriptor exhaustion, with a short backoff. It returns only for
cancellation or a permanent listener error.

## Text comparison

Pass decoded UTF-8 to `UnicodeCasemap`, then compare the resulting keys as
octets. The function follows RFC 5051 by titlecasing and decomposing one
code point at a time. Invalid UTF-8 keeps the original bytes. This is a
comparison key, unsuitable for displaying text or identifying mailboxes.

## Session modes

An authenticated client uses IMAP4rev1 until it sends `ENABLE IMAP4rev2`.
The latter enables UTF-8 paths and headers, ESEARCH by default, decoded
fetches, the selected mailbox LIST response and a CLOSED boundary between
selections. Recent and the first-unseen hint are omitted in that mode.
Set Server.DisableRev2 to offer only IMAP4rev1 extensions.

A legacy client may instead use `ENABLE UTF8=ACCEPT`. Omit SEARCH CHARSET
in that mode. APPEND with international headers requires prior negotiation.
Use SASL PLAIN inside TLS for non-ASCII credentials. Client.Login selects
this automatically. All stores should check ValidMailboxName before
creating a folder through another interface. Use NFC for every path.
The server never rewrites the stored body when serving a legacy client.

## Storage contract

Use a permanent mailbox ID, a nonzero UIDValidity per UID epoch and strictly increasing UIDs. Never reuse a UID in one epoch. After a destructive restore issue a new UIDValidity. Store a message's original bytes, internal date and size immutably. Return a View sorted by UID. A nonzero revision must change when visible contents or flags change. A matching revision can skip the full reload. Leave it zero to always return all entries.

Resolve writes using the UIDs supplied by the server inside a transaction. Apply Update to the latest flags under lock. Delete only selected UIDs that still have the Deleted flag. Commit the destination, quota accounting and source removal together for MOVE. Return only actual mappings in ascending source order. Treat Content as a random-access immutable file, and close any backend resources in Close.

## Offline synchronization

Return a `ModSeqStore` from authentication to advertise CONDSTORE. Persist
a positive 63-bit `HighestModSeq` per mailbox and a `ModSeq` per entry.
Advance the counter under a write lock on every effective change and use
the new value for the affected row. A move changes both mailboxes. Supply
versions in Mailboxes, View and both flag methods. The optional view
revision may also encode unrelated changes such as access revocation.

Compare the inclusive bound in StoreFlagsSince under the same lock as the
write. Include all successful rows, even unchanged ones, and separately
return the sorted UIDs that exceeded the bound. A client can then merge
conflicts from the MODIFIED response. One version per message suffices for
all flags. MODSEQ search is inclusive. CHANGEDSINCE is exclusive and runs
after PARTIAL selects its page.

A `ResyncStore` also enables QRESYNC after login. In ExpungedSince check
current access and return UIDs removed after the first bound through the
second, in UID order. Truncate old history as needed. Return incomplete
history when the lower bound predates the retained data. The server then
intersects the requested intervals with gaps below UIDNEXT. It considers
client sequence matches and never expands an untrusted UID range.

A client can send `ENABLE QRESYNC` followed by
`SELECT INBOX (QRESYNC (123 456 1:900))`. The parameters are UIDVALIDITY,
the saved HIGHESTMODSEQ and optional known UIDs. VANISHED (EARLIER) reports
prior removals. VANISHED without EARLIER updates the live sequence map.
A different UIDVALIDITY invalidates the client cache and skips the delta.

## Client

Use ClientOptions.PreferRev2 to negotiate IMAP4rev2 after authentication.
Call Rev2 after Login to check the result. ClientOptions.MaxUIDs bounds
the size of a single expanded UID search result. It defaults to 1000000.
Call Capabilities to refresh the server's current capabilities.

For an existing account on port 143, set ClientOptions.StartTLS. Dial
requires a successful upgrade and a verified TLS certificate before
returning. It discards pre-upgrade capabilities and queries again over
TLS. Never fall back to a cleartext session. Serve accepts implicit TLS
only.

Call `Dial(ctx, "mail.example.org:993", ClientOptions{})`, then Login, List and Select. Track UIDValidity alongside the highest completed UID. UIDs returns matches at or above a checkpoint. Fetch passes the literal to a synchronous callback. Consume or copy the reader during the call. Use a separate connection for concurrent work, including from IDLE callbacks. Close the connection on cancellation or a transport error. Install private CA roots with tls.Config.RootCAs.

Fetch, StoreFlags, Copy and Expunge accept any number of UIDs. A
selection too long for one command line is sent as several commands,
each atomic only on its own. The first failure stops the sequence. A
request that cannot be encoded returns ErrSyntax and leaves the
connection usable.

## Search

Use `UID SEARCH RETURN (COUNT ALL SAVE) UNSEEN` to request the
number and UID ranges of unseen messages. `UID FETCH $ FLAGS` reuses
the result without resending every range. SAVE alone omits the
untagged response. Saved results are session local, follow UIDs
through expunges and reset on each successful SELECT or EXAMINE.

### Pages

- `UID SEARCH RETURN (COUNT PARTIAL -1:-50) UNSEEN` returns a total
  and the last 50 matching UIDs in mailbox order. A range beyond the
  available matches returns NIL. Positive indexes start at one.
- `UID FETCH 5:* (UID FLAGS) (PARTIAL 1:20)` addresses a page of existing
  messages in that UID range. Missing UIDs consume no positions.
- With ordering enabled, `UID SORT RETURN (PARTIAL 1:10 MIN MAX)
  (REVERSE DATE) UTF-8 ALL` returns the ten newest plus the two ends
  of the sorted result. ESEARCH preserves the requested sort order.

With SAVE, PARTIAL stores the page plus any requested MIN and MAX.
COUNT stores all matches. Later uses of `$` always have mailbox order.

## Mailbox status

Populate the Messages, Unseen, Deleted and Size fields of each selectable
Mailbox. Deleted counts messages with the Deleted flag, including messages
still awaiting expunge. Size is the sum of message octets. Request all
counts with `LIST "" "*" RETURN (STATUS (MESSAGES UNSEEN DELETED SIZE))`.
Use RECURSIVEMATCH with SUBSCRIBED or SPECIAL-USE to discover descendants
without fetching a full hierarchy.

## Decoded sections

Request `BINARY.SIZE[2]` and `BINARY.PEEK[2]<0.8192>` to read the decoded
size and first 8192 octets of the second leaf part. Text uses CRLF.
A size request alone counts bytes in memory. Reads spool decoded parts
to a private file in TempDir and share ranges from the same part.
Budget up to twice the stored message size per simultaneous reader
for line ending conversion, plus header overhead. A failed decode
does not mark that message as seen. No binary APPEND is advertised.

## Scope

The server supports IMAP4rev1, IMAP4rev2, ID, ENABLE, UTF8=ACCEPT, LITERAL-, NAMESPACE, UIDPLUS, MOVE, UNSELECT, IDLE, ESEARCH, SEARCHRES, LIST-EXTENDED, LIST-STATUS, CHILDREN, STATUS=SIZE, APPENDLIMIT and SPECIAL-USE. It supports US-ASCII and UTF-8 searches. Recent is reported as zero in IMAP4rev1. The client uses IMAP4rev1 by default. Server-side STARTTLS and OAuth are outside the advertised profile. Use interoperable test fixtures and verify your target clients before rollout.

## Optional header batches

Implement HeaderStore on the authenticated Store to read up to 128
top-level headers per call. Every batch is scoped to one command,
selected mailbox and its UIDs. Recheck credentials and access even
when serving a cached header. Supply the exact original bytes through
the terminating blank line. Omit missing entries to fall back to Open.
A storage error stops the command. Do not return normalized titles,
reformatted addresses, or MIME part headers here. A query on flags or
size alone never needs a batch. Body searches and message content always
use Open. Fetching a header without PEEK keeps normal Seen semantics.

## Ordering and conversations

The server advertises I18NLEVEL=1. SEARCH compares transfer-decoded text
with UnicodeCasemap. If character conversion fails, the comparison uses
the original decoded octets. Unknown character sets sort after UTF-8.

To enable RFC 5256 and RFC 5957, set Server.BaseSubject to a thread-safe
function implementing RFC 5256 section 2.1. The server first decodes
the MIME subject. The function returns the base subject and whether it
removed a reply or forwarding marker. For example, an application using
github.com/goloop/message can assign `srv.BaseSubject = message.BaseSubject`.
Leave it nil to omit these capabilities.

- `UID SORT (DISPLAYFROM REVERSE DATE) UTF-8 UNSEEN` orders unread mail
  by the displayed name, then by sent date. The last tie breaker always
  preserves sequence order. ARRIVAL and SIZE use the selected view.
- `THREAD ORDEREDSUBJECT UTF-8 ALL` groups equal base subjects and returns
  sequence numbers in chronological order, one level below each root.
- `UID THREAD REFERENCES UTF-8 ALL` uses normalized, case-sensitive IDs.
  An absent ancestor can group siblings. Duplicate IDs, cycles and
  truncated reference chains do not duplicate messages in the result.

A sort or threading request has a 64 MiB budget for retained text and
index entries in addition to the selected view. REFERENCES accepts up
to 2048 IDs per message and bounds link traversal independently. Requests
over these limits return ErrLimit without a partial response.

## Command statistics

Server.Observe reports the command name, status and elapsed processing
time for each dispatched command. UID operations use the base command,
for example FETCH. Unknown verbs map to OTHER. Status is OK, NO, BAD or
BYE. IDLE includes time waiting for DONE. The observer receives no tags,
arguments, replies or error strings. Keep the callback short and safe for
concurrent calls.
