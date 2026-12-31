// Package imap implements a TLS-only IMAP client and server. A backend
// supplies per-account folders, ordered UID views and immutable messages.
// Identifiers on this boundary are UIDs, never volatile sequence numbers.
package imap

import (
	"context"
	"errors"
	"io"
	"time"
)

var (
	ErrTLSRequired = errors.New("imap: verified TLS is required")
	ErrSyntax      = errors.New("imap: invalid command")
	ErrMissing     = errors.New("imap: object not found")
	ErrDenied      = errors.New("imap: permission denied")
	ErrConflict    = errors.New("imap: conflicting operation")
	ErrRevoked     = errors.New("imap: session revoked")
	ErrQuota       = errors.New("imap: quota exceeded")
	ErrLimit       = errors.New("imap: request limit exceeded")
	ErrMessage     = errors.New("imap: invalid message")
	ErrClosed      = errors.New("imap: connection closed")
	// ErrUnavailable reports a passing failure of the backend.
	ErrUnavailable = errors.New("imap: temporarily unavailable")
	// ErrExpired and ErrDisabled refuse a login with valid credentials.
	// Return them only after the password has been verified, otherwise
	// they reveal which accounts exist.
	ErrExpired  = errors.New("imap: credentials expired")
	ErrDisabled = errors.New("imap: account disabled")
)

// Flags are persistent system flags. Recent is never client-settable.
type Flags uint8

const (
	Seen Flags = 1 << iota
	Answered
	Flagged
	Deleted
	Draft
)

// Mailbox.Name is a decoded UTF-8 path. A slash separates levels. ID is
// immutable even across renames. Use one distinct UIDValidity per mailbox.
// Supported Use values are Archive, Drafts, Junk, Sent and Trash.
type Mailbox struct {
	ID, Name, Use             string
	Subscribed                bool
	ReadOnly                  bool
	UIDValidity, UIDNext      uint32
	Messages, Unseen, Deleted uint32
	Size                      int64
	// HighestModSeq is the persistent change counter for ModSeqStore.
	HighestModSeq int64
}

// Entry describes one message in a mailbox snapshot.
type Entry struct {
	UID uint32
	// ModSeq is the most recent change to this entry within the folder.
	ModSeq   int64
	Flags    Flags
	Keywords []string
	Size     int64
	Date     time.Time
}

// View must contain all visible entries sorted by strictly increasing UID.
// Return Unchanged only for the same mailbox and a matching nonzero Revision.
// The returned Entries and Keywords are owned by the server.
type View struct {
	Box       Mailbox
	Revision  uint64
	Unchanged bool
	Entries   []Entry
}

// Content is an immutable, seekable RFC 5322 message. Its length and internal
// date for a given mailbox, UIDValidity and UID may never change.
type Content interface {
	io.ReaderAt
	io.Closer
}

type Action string

const (
	Create      Action = "CREATE"
	Rename      Action = "RENAME"
	Delete      Action = "DELETE"
	Subscribe   Action = "SUBSCRIBE"
	Unsubscribe Action = "UNSUBSCRIBE"
)

// Change names a mailbox operation. Name and NewName are full UTF-8 paths.
type Change struct {
	Action        Action
	Name, NewName string
}

type Operation uint8

const (
	Replace Operation = iota
	Add
	Remove
)

// Update is applied to the current state under the backend's write lock.
type Update struct {
	Mode     Operation
	Flags    Flags
	Keywords []string
}

// Mapping describes a successful COPY or MOVE for one source UID.
type Mapping struct{ Source, Destination uint32 }

// Delivery is consumed synchronously by Store.Append.
type Delivery struct {
	Date     time.Time
	Flags    Flags
	Keywords []string
	Size     int64
	Body     io.Reader
}

// Store is scoped to one authenticated connection. Verify access in every
// read and mutation, including IDLE refreshes. Return ErrRevoked for a
// closed session, ErrMissing for vanished objects and wrap other errors as
// needed. Errors from storage are never passed verbatim to the peer.
//
// All writes use UIDs and should commit atomically. Skip concurrently
// expunged UIDs. Expunge removes only entries still marked Deleted within
// the supplied UID set. Never interpret an empty selection as all entries.
type Store interface {
	Check(context.Context) error
	Mailboxes(context.Context) ([]Mailbox, error)
	Change(context.Context, Change) error
	View(context.Context, string, uint64) (View, error)
	Open(context.Context, string, uint32) (Content, error)
	StoreFlags(context.Context, string, []uint32, Update) ([]Entry, error)
	Append(context.Context, string, Delivery) (uint32, error)
	Copy(context.Context, string, string, []uint32, bool) ([]Mapping, error)
	Expunge(context.Context, string, []uint32) error
	Close() error
}
