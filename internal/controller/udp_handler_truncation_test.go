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
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	proxyv1alpha1 "github.com/snarlysodboxer/undying-proxy/api/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
)

// freeUDPPort returns a UDP port that is currently free on localhost.
func freeUDPPort(t *testing.T) int {
	t.Helper()

	conn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatalf("failed to find free port: %v", err)
	}
	defer conn.Close()

	return conn.LocalAddr().(*net.UDPAddr).Port
}

// roundTripUDP sends payload through a forwarder to an echo target and returns the reply.
func roundTripUDP(t *testing.T, name string, bufferBytes int, payload []byte) []byte {
	t.Helper()

	target, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatalf("failed to listen on target: %v", err)
	}
	defer target.Close()

	go func() {
		buf := make([]byte, 65535)
		for {
			n, addr, err := target.ReadFromUDP(buf)
			if err != nil {
				return
			}
			_, _ = target.WriteToUDP(buf[:n], addr)
		}
	}()

	listenPort := freeUDPPort(t)
	unDyingProxy := &proxyv1alpha1.UnDyingProxy{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: proxyv1alpha1.UnDyingProxySpec{
			UDP: &proxyv1alpha1.UDP{
				ListenPort: listenPort,
				TargetHost: "127.0.0.1",
				TargetPort: target.LocalAddr().(*net.UDPAddr).Port,
			},
		},
	}

	forwarder, err := setupUDPForwarder(unDyingProxy, bufferBytes, 0)
	if err != nil {
		t.Fatalf("failed to setup forwarder: %v", err)
	}
	defer func() {
		go func() { forwarder.closeChan <- struct{}{} }()
		_ = forwarder.listenerConnection.Close()
	}()

	client, err := net.DialUDP("udp", nil, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: listenPort})
	if err != nil {
		t.Fatalf("failed to dial forwarder: %v", err)
	}
	defer client.Close()

	if _, err := client.Write(payload); err != nil {
		t.Fatalf("client write failed: %v", err)
	}

	if err := client.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatalf("failed to set read deadline: %v", err)
	}
	buf := make([]byte, 65535)
	n, err := client.Read(buf)
	if err != nil {
		t.Fatalf("client read failed: %v", err)
	}

	return buf[:n]
}

// TestUDPForwarderLargeDatagram verifies a datagram larger than 1024 bytes is forwarded intact.
func TestUDPForwarderLargeDatagram(t *testing.T) {
	payload := bytes.Repeat([]byte("x"), 1400)

	got := roundTripUDP(t, "test-udp-large", 65535, payload)
	if !bytes.Equal(got, payload) {
		t.Fatalf("got %d bytes back, want %d", len(got), len(payload))
	}

	truncated := testutil.ToFloat64(mUDPTruncatedPacketsTotal.WithLabelValues("test-udp-large", "fromClientsToTarget"))
	if truncated != 0 {
		t.Fatalf("truncated counter = %v, want 0", truncated)
	}
}

// TestUDPForwarderTruncationDetected verifies a datagram larger than the buffer is counted as truncated.
func TestUDPForwarderTruncationDetected(t *testing.T) {
	payload := bytes.Repeat([]byte("x"), 1400)

	got := roundTripUDP(t, "test-udp-small", 1024, payload)
	if len(got) != 1024 {
		t.Fatalf("got %d bytes back, want truncated 1024", len(got))
	}

	truncated := testutil.ToFloat64(mUDPTruncatedPacketsTotal.WithLabelValues("test-udp-small", "fromClientsToTarget"))
	if truncated != 1 {
		t.Fatalf("truncated counter = %v, want 1", truncated)
	}
}

// TestSetUDPReceiveBuffer verifies the requested SO_RCVBUF is applied, using a
// size below the usual net.core.rmem_max.
func TestSetUDPReceiveBuffer(t *testing.T) {
	conn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatalf("failed to listen: %v", err)
	}
	defer conn.Close()

	const wantBytes = 65536
	setUDPReceiveBuffer(ctrl.Log.WithName("test"), conn, wantBytes)

	gotBytes, err := udpReceiveBufferBytes(conn)
	if err != nil {
		t.Fatalf("failed to read receive buffer: %v", err)
	}
	// Linux reports double the requested value.
	if gotBytes < wantBytes {
		t.Fatalf("receive buffer = %d, want at least %d", gotBytes, wantBytes)
	}
}
