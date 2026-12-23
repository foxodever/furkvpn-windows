// guardtest is a developer tool: it closes the internet the way Kill switch does (internal/guard)
// and keeps it closed for a while, to see on a real Windows what gets out meanwhile. Run it as an
// administrator and try the network from other programs; the filters go when it ends, however it
// ends. It also says what it can reach itself: the program that holds the filters is the one let
// out (the service has to reach its servers).
//
//	guardtest -for 30s            with the DNS leak protection (port 53 closed past the adapter)
//	guardtest -for 30s -dns       without it
package main

import (
	"context"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"time"

	"furkvpn/internal/guard"
)

func main() {
	hold := flag.Duration("for", 30*time.Second, "how long to keep the internet closed")
	dns := flag.Bool("dns", false, "leave DNS to the network's own servers open")
	address := flag.String("dial", "1.1.1.1:443", "an address this program connects to meanwhile")
	resolver := flag.String("resolver", "8.8.8.8:53", "a DNS server this program asks itself, as the core does")
	url := flag.String("url", "", "a page this program asks for meanwhile, looking its name up the way the service does")
	flag.Parse()

	if err := guard.Raise(!*dns); err != nil {
		fmt.Println("not closed:", err)
		os.Exit(1)
	}
	fmt.Println("closed for", *hold)
	start := time.Now()
	if conn, err := net.DialTimeout("tcp", *address, 5*time.Second); err != nil {
		fmt.Println("this program,", *address+":", err)
	} else {
		conn.Close()
		fmt.Println("this program,", *address+": connected in", time.Since(start).Round(time.Millisecond))
	}
	// With sockets of its own, not through Windows' DNS client (which is another program).
	own := &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, *resolver)
	}}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	if ips, err := own.LookupHost(ctx, "ya.ru"); err != nil {
		fmt.Println("this program, a name through", *resolver+":", err)
	} else {
		fmt.Println("this program, a name through", *resolver+":", ips[0])
	}
	cancel()
	// The way the service itself looks names up meanwhile.
	ctx, cancel = context.WithTimeout(context.Background(), 8*time.Second)
	if ips, err := guard.Resolver().LookupHost(ctx, "ya.ru"); err != nil {
		fmt.Println("this program, a name the service's way:", err)
	} else {
		fmt.Println("this program, a name the service's way:", ips[0])
	}
	cancel()
	if *url != "" {
		start = time.Now()
		client := &http.Client{Timeout: 20 * time.Second, Transport: &http.Transport{
			DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
				return (&net.Dialer{Timeout: 10 * time.Second, Resolver: guard.Resolver()}).DialContext(ctx, network, address)
			},
		}}
		if resp, err := client.Get(*url); err != nil {
			fmt.Println("this program,", *url+":", err, "after", time.Since(start).Round(time.Millisecond))
		} else {
			resp.Body.Close()
			fmt.Println("this program,", *url+":", resp.Status, "in", time.Since(start).Round(time.Millisecond))
		}
	}
	if left := *hold - time.Since(start); left > 0 {
		time.Sleep(left)
	}
	guard.Lower()
	fmt.Println("open")
}
