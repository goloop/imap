package imap

import (
	"context"
	"errors"
	"fmt"
	"net"
	"testing"
)

func TestLoginErrors(t *testing.T) {
	secret := errors.New("dial tcp 10.0.0.5:5432: connection refused")
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"no store", nil, "NO [AUTHENTICATIONFAILED] Login rejected"},
		{"denied", ErrDenied, "NO [AUTHENTICATIONFAILED] Login rejected"},
		{"wrapped denied", fmt.Errorf("lookup: %w", ErrDenied), "NO [AUTHENTICATIONFAILED] Login rejected"},
		{"limit", ErrLimit, "NO [LIMIT] Too many login attempts"},
		{"expired", ErrExpired, "NO [EXPIRED] Credentials have expired"},
		{"disabled", ErrDisabled, "NO [CONTACTADMIN] Account is disabled"},
		{"unavailable", ErrUnavailable, "NO [UNAVAILABLE] Temporary failure, try again later"},
		{"storage", secret, "NO [UNAVAILABLE] Temporary failure, try again later"},
		{"timeout", context.DeadlineExceeded, "NO [UNAVAILABLE] Temporary failure, try again later"},
		{"outage over denied", errors.Join(ErrDenied, ErrUnavailable), "NO [UNAVAILABLE] Temporary failure, try again later"},
		{"closed", ErrClosed, "NO [UNAVAILABLE] Temporary failure, try again later"},
		{"revoked", ErrRevoked, "NO [UNAVAILABLE] Temporary failure, try again later"},
	} {
		for _, command := range []string{`LOGIN "user" "pass"`, "AUTHENTICATE PLAIN AHVzZXIAcGFzcw=="} {
			s := session{cfg: Server{Authenticate: func(context.Context, net.Addr, string, string) (Store, error) {
				return nil, tc.err
			}}, conn: quiet{}}
			args, err := tokens("a "+command, nil)
			if err != nil {
				t.Fatal(err)
			}
			err = s.dispatch(t.Context(), args[1].upper(), args[2:])
			if err == nil || failure(err) != tc.want || s.failures != 1 || s.store != nil {
				t.Errorf("%s: %s: %v, %d failures", tc.name, command, err, s.failures)
			}
			if errors.Is(err, ErrClosed) || errors.Is(err, ErrRevoked) {
				t.Errorf("%s: login error ends the session", tc.name)
			}
		}
	}
}

// An outage leaves the connection usable, and the same password works later.
func TestLoginOutage(t *testing.T) {
	down := true
	dial, _ := start(t, func(srv *Server) {
		next := srv.Authenticate
		srv.Authenticate = func(ctx context.Context, addr net.Addr, user, password string) (Store, error) {
			if down {
				down = false
				return nil, errors.New("storage is down")
			}
			return next(ctx, addr, user, password)
		}
	}, nil)
	p := dial()
	p.want("LOGIN user pass", "z0 NO [UNAVAILABLE]")
	p.want("LOGIN user pass", "z0 OK")
}
