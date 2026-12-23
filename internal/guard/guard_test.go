package guard

import (
	"net"
	"testing"
)

// Windows' DNS client is another program: with DNS closed its queries don't leave, and the service
// would not find furkapp.net or the subscription's host while it waits for the VPN to come back.
func TestTheServiceLooksNamesUpItselfWhileDNSIsClosed(t *testing.T) {
	t.Cleanup(Lower)
	if Resolver() != net.DefaultResolver {
		t.Fatal("with the internet open, names are looked up the usual way")
	}

	if err := Raise(false); err != nil {
		t.Fatal(err)
	}
	if Resolver() != net.DefaultResolver {
		t.Fatal("the router's resolver stays reachable: names are looked up the usual way")
	}

	if err := Raise(true); err != nil {
		t.Fatal(err)
	}
	r := Resolver()
	if r == net.DefaultResolver || !r.PreferGo {
		t.Fatal("with DNS closed the service asks the DNS servers with its own sockets")
	}

	Lower()
	if Resolver() != net.DefaultResolver {
		t.Fatal("after the internet is open again, names are looked up the usual way")
	}
}
