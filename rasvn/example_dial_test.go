package rasvn_test

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"syscall"
	"time"

	"github.com/otuschhoff/go-svn/ra"
	_ "github.com/otuschhoff/go-svn/rasvn"
)

// A Control function sees the IP address after the name lookup, for each address that is tried.
func Example_networkPolicy() {
	errBlocked := errors.New("address not allowed")
	dialer := &net.Dialer{
		Timeout: 10 * time.Second,
		Control: func(_, address string, _ syscall.RawConn) error {
			target, err := netip.ParseAddrPort(address)
			if err != nil {
				return err
			}
			if target.Addr().Unmap().IsLoopback() {
				return errBlocked
			}
			return nil
		},
	}
	_, _, err := ra.Open(context.Background(), "svn://127.0.0.1/repo", &ra.Callbacks{DialContext: dialer.DialContext})
	fmt.Println(errors.Is(err, errBlocked))
	// Output: true
}
