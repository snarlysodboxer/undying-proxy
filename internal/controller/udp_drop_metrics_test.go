/*
Copyright 2024 david amick.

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

package controller

import (
	"bytes"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	ctrl "sigs.k8s.io/controller-runtime"
)

// sampleProcNetSNMP is a trimmed /proc/net/snmp.
const sampleProcNetSNMP = `Ip: Forwarding DefaultTTL InReceives
Ip: 1 64 12345
Udp: InDatagrams NoPorts InErrors OutDatagrams RcvbufErrors SndbufErrors InCsumErrors IgnoredMulti MemErrors
Udp: 33601 32 60 33601 60 0 0 0 0
UdpLite: InDatagrams NoPorts InErrors OutDatagrams RcvbufErrors SndbufErrors InCsumErrors IgnoredMulti MemErrors
UdpLite: 0 0 0 0 0 0 0 0 0
`

// TestReadKernelUDPCounters verifies the Udp section is parsed and UdpLite is ignored.
func TestReadKernelUDPCounters(t *testing.T) {
	path := filepath.Join(t.TempDir(), "snmp")
	if err := os.WriteFile(path, []byte(sampleProcNetSNMP), 0o600); err != nil {
		t.Fatalf("failed to write sample: %v", err)
	}

	values, err := readKernelUDPCounters(path)
	if err != nil {
		t.Fatalf("readKernelUDPCounters: %v", err)
	}

	want := map[string]float64{"InDatagrams": 33601, "RcvbufErrors": 60, "InErrors": 60, "NoPorts": 32}
	for field, wantValue := range want {
		if values[field] != wantValue {
			t.Errorf("%s = %v, want %v", field, values[field], wantValue)
		}
	}
}

// TestKernelUDPCollector verifies the collector exports the parsed counters.
func TestKernelUDPCollector(t *testing.T) {
	path := filepath.Join(t.TempDir(), "snmp")
	if err := os.WriteFile(path, []byte(sampleProcNetSNMP), 0o600); err != nil {
		t.Fatalf("failed to write sample: %v", err)
	}

	collector := &kernelUDPCollector{path: path}
	if count := testutil.CollectAndCount(collector); count != len(kernelUDPCounters) {
		t.Fatalf("collected %d metrics, want %d", count, len(kernelUDPCounters))
	}

	expected := `# HELP undying_proxy_kernel_udp_rcvbuf_errors_total UDP datagrams dropped because a socket receive buffer was full (from /proc/net/snmp)
# TYPE undying_proxy_kernel_udp_rcvbuf_errors_total counter
undying_proxy_kernel_udp_rcvbuf_errors_total 60
`
	err := testutil.CollectAndCompare(collector, strings.NewReader(expected), "undying_proxy_kernel_udp_rcvbuf_errors_total")
	if err != nil {
		t.Fatalf("unexpected rcvbuf errors metric: %v", err)
	}
}

// TestSocketDropTrackerCountsKernelDrops overflows a tiny receive buffer and
// verifies the SO_RXQ_OVFL drop count reaches the per-forwarder counter.
func TestSocketDropTrackerCountsKernelDrops(t *testing.T) {
	receiver, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatalf("failed to listen: %v", err)
	}
	defer receiver.Close()

	if err := receiver.SetReadBuffer(4096); err != nil {
		t.Fatalf("failed to shrink receive buffer: %v", err)
	}
	enableUDPDropCounting(ctrl.Log.WithName("test"), receiver)

	sender, err := net.DialUDP("udp", nil, receiver.LocalAddr().(*net.UDPAddr))
	if err != nil {
		t.Fatalf("failed to dial: %v", err)
	}
	defer sender.Close()

	payload := bytes.Repeat([]byte("x"), 1000)
	for range 200 {
		if _, err := sender.Write(payload); err != nil {
			t.Fatalf("send failed: %v", err)
		}
	}

	tracker := newSocketDropTracker("test-drops", "fromTargetToClient")
	data := make([]byte, 2048)
	controlData := make([]byte, udpDropCountControlBytes)
	read := func() bool {
		if err := receiver.SetReadDeadline(time.Now().Add(200 * time.Millisecond)); err != nil {
			t.Fatalf("failed to set deadline: %v", err)
		}
		_, controlBytesRead, _, _, err := receiver.ReadMsgUDP(data, controlData)
		if err != nil {
			return false
		}
		tracker.observe(controlData[:controlBytesRead])

		return true
	}

	// the drop count is carried by the first datagram queued after the drops
	for read() {
	}
	if _, err := sender.Write(payload); err != nil {
		t.Fatalf("send failed: %v", err)
	}
	if !read() {
		t.Fatal("did not receive the datagram sent after the drops")
	}

	drops := testutil.ToFloat64(mUDPSocketDropsTotal.WithLabelValues("test-drops", "fromTargetToClient"))
	if drops <= 0 {
		t.Fatalf("drop counter = %v, want > 0", drops)
	}
	t.Logf("kernel dropped %v datagrams", drops)
}
