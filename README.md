[![deps.dev](https://img.shields.io/badge/deps.dev-insights-4c8dbc)](https://deps.dev/go/github.com%2Fgoloop%2Fimap) [![License](https://img.shields.io/badge/license-MIT-brightgreen)](https://github.com/goloop/imap/blob/master/LICENSE) [![Go Reference](https://img.shields.io/badge/godoc-reference-blue)](https://pkg.go.dev/github.com/goloop/imap) [![Stay with Ukraine](https://img.shields.io/static/v1?label=Stay%20with&message=Ukraine%20%E2%99%A5&color=ffD700&labelColor=0057B8&style=flat)](https://u24.gov.ua/)

# imap

IMAP client and server for Go with implicit TLS, UID-based storage, IDLE and streaming MIME section reads.

## Features

- Serve IMAP4rev1 and opt-in IMAP4rev2 on an implicit TLS listener with a session-scoped Store.
- Keep stable UIDs across sessions and return UIDPLUS mappings for APPEND, COPY and MOVE.
- Fetch envelopes, body structures, headers, MIME parts and byte ranges without loading whole blobs into RAM.
- Read decoded attachment sizes and byte ranges with the IMAP4rev2 BINARY fetch items.
- Batch exact headers through an optional HeaderStore for search and envelope fetches.
- Search multilingual text with I18NLEVEL=1 and RFC 5051 octet fallback.
- Track command outcomes without credentials or message data.
- Use CONDSTORE and QRESYNC with a versioned backend for offline clients.
- Page through large result sets with PARTIAL, ESORT and UID FETCH ranges.
- Enable SORT, SORT=DISPLAY and THREAD with a shared base subject extractor.
- Reconstruct conversations from References and In-Reply-To, including missing ancestors.
- Support nested SEARCH, ESEARCH and saved results, STORE, IDLE, special-use folders and international mailbox names.
- List subscriptions and matching descendants, with counts and byte sizes in the same request.
- Read incrementally over verified implicit TLS or mandatory STARTTLS. Optionally negotiate IMAP4rev2.

## Installation

```sh
go get github.com/goloop/imap
```

```go
import "github.com/goloop/imap"
```

Requires Go 1.26 or newer. Uses `golang.org/x/text` for character sets and Unicode normalization.

## Quick start

```go
package main

import (
    "fmt"

    "github.com/goloop/imap"
)

func main() {
    wire := imap.EncodeMailbox("Archive/Пошта & work")
    name, err := imap.DecodeMailbox(wire)
    if err != nil {
        panic(err)
    }
    fmt.Println(wire, name)
}
```

## Documentation

- [DOC.md](DOC.md) / [DOC.UK.md](DOC.UK.md)
- [pkg.go.dev/github.com/goloop/imap](https://pkg.go.dev/github.com/goloop/imap)
- [CHANGELOG.md](CHANGELOG.md)

## Contributing

Before submitting a change, run `go test -race ./...`, `go vet ./...` and `gofmt -l .`.

## License

MIT - [LICENSE](LICENSE).

## Release v1.1.0

Adds APPENDLIMIT, graceful shutdown and literal refusals that keep the session, and makes synchronization several times cheaper.
