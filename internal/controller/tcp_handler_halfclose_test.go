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
	"io"
	"net"
	"testing"
	"time"

	ctrl "sigs.k8s.io/controller-runtime"
)

// dialThroughForwarder starts a forwarder in front of targetAddr for a single
// connection, and returns a client connection to it and a cleanup func.
func dialThroughForwarder(t *testing.T, targetAddr string) (*net.TCPConn, func()) {
	t.Helper()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("failed to listen: %v", err)
	}

	forwarder := &tcpForwarder{
		name:      "test",
		closeChan: make(chan struct{}),
		log:       ctrl.Log.WithName("test"),
	}

	go func() {
		connToListener, err := listener.Accept()
		if err != nil {
			return
		}
		forwardTCPConnection(forwarder, connToListener, targetAddr)
	}()

	conn, err := net.Dial("tcp", listener.Addr().String())
	if err != nil {
		listener.Close()
		t.Fatalf("failed to dial forwarder: %v", err)
	}

	tcpConn, ok := conn.(*net.TCPConn)
	if !ok {
		conn.Close()
		listener.Close()
		t.Fatalf("expected *net.TCPConn, got %T", conn)
	}

	cleanup := func() {
		conn.Close()
		listener.Close()
	}

	return tcpConn, cleanup
}

// TestForwardTCPConnectionHalfClose verifies that after the client half-closes
// its write side, the target's reply is still delivered to the client.
func TestForwardTCPConnectionHalfClose(t *testing.T) {
	clientPayload := []byte("client-handshake")
	serverReply := []byte("server-reply-after-client-half-close")

	// target: read until EOF, then reply
	targetListener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("failed to listen on target: %v", err)
	}
	defer targetListener.Close()

	serverDone := make(chan error, 1)
	go func() {
		conn, err := targetListener.Accept()
		if err != nil {
			serverDone <- err
			return
		}
		defer conn.Close()

		received, err := io.ReadAll(conn)
		if err != nil {
			serverDone <- err
			return
		}
		if !bytes.Equal(received, clientPayload) {
			serverDone <- &mismatchError{want: clientPayload, got: received}
			return
		}

		_, err = conn.Write(serverReply)
		serverDone <- err
	}()

	conn, cleanup := dialThroughForwarder(t, targetListener.Addr().String())
	defer cleanup()

	if _, err := conn.Write(clientPayload); err != nil {
		t.Fatalf("client write failed: %v", err)
	}
	if err := conn.CloseWrite(); err != nil {
		t.Fatalf("client CloseWrite failed: %v", err)
	}

	if err := conn.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatalf("failed to set read deadline: %v", err)
	}
	got, err := io.ReadAll(conn)
	if err != nil {
		t.Fatalf("client read after half-close failed: %v", err)
	}
	if !bytes.Equal(got, serverReply) {
		t.Fatalf("client got %q after half-close, want %q", got, serverReply)
	}

	select {
	case err := <-serverDone:
		if err != nil {
			t.Fatalf("target server error: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for target server")
	}
}

type mismatchError struct {
	want []byte
	got  []byte
}

func (e *mismatchError) Error() string {
	return "target received " + string(e.got) + ", want " + string(e.want)
}
