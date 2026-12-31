/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package proxy

import (
	"net"
	"net/http"
	"net/http/httptest"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"
)

// Every upstream connection must carry the limit after which the kernel gives
// up on a machine that no longer acknowledges anything. What the limit does
// needs a machine that disappears, which a loopback test cannot show.
func TestUpstreamConnectionsGiveUpOnSilentMachines(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	defer srv.Close()
	conn, err := newUpstreamTransport(nil).DialContext(t.Context(), "tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	raw, err := conn.(*net.TCPConn).SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	option := func(name int) int {
		var value int
		var optErr error
		if err := raw.Control(func(fd uintptr) {
			value, optErr = syscall.GetsockoptInt(int(fd), unix.IPPROTO_TCP, name)
		}); err != nil || optErr != nil {
			t.Fatal(err, optErr)
		}
		return value
	}
	if got, want := option(unix.TCP_USER_TIMEOUT), int(upstreamSilenceLimit.Milliseconds()); got != want {
		t.Errorf("TCP_USER_TIMEOUT = %d ms, want %d", got, want)
	}
	if got, want := option(unix.TCP_KEEPIDLE), int(upstreamSilenceLimit.Seconds()/3); got != want {
		t.Errorf("TCP_KEEPIDLE = %d s, want %d", got, want)
	}
}
