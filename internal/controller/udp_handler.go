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
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"sync"
	"syscall"
	"time"

	"github.com/go-logr/logr"
	proxyv1alpha1 "github.com/snarlysodboxer/undying-proxy/api/v1alpha1"
	v1 "k8s.io/api/core/v1"
	ctrl "sigs.k8s.io/controller-runtime"
)

var (
	// udpForwarders maps UnDyingProxy names to their active udpForwarder instances.
	udpForwarders = make(map[string]*udpForwarder)
	// udpForwardersMux protects concurrent access to the udpForwarders map.
	udpForwardersMux = &sync.Mutex{}
)

// udpForwarder tracks the UDP listener connection and active client connections
// for a specific UnDyingProxy resource.
type udpForwarder struct {
	name                     string
	closeChan                chan struct{} // Signals the forwarder goroutines to shut down.
	listenAddress            *net.UDPAddr  // The address the proxy listens on.
	targetAddress            *net.UDPAddr  // The target address to forward packets to.
	listenerConnection       *net.UDPConn  // The main UDP connection listening for client packets.
	clients                  sync.Map      // Active clients, keyed by client address string, with *udpClient values.
	writeTimeout             time.Duration // Timeout for writing packets (to target and back to client).
	readTimeout              time.Duration // Time without packets from a client after which it is removed.
	udpBufferBytes           int           // Size of the buffer used for reading/writing UDP packets.
	socketReceiveBufferBytes int           // SO_RCVBUF to request on each socket, 0 keeps the kernel default.
	log                      logr.Logger
}

// udpClient tracks an individual client connection to the proxy and its corresponding
// connection to the target service.
type udpClient struct {
	// clientAddress is the address of the connecting client.
	clientAddress *net.UDPAddr
	// targetConnection is the dedicated UDP connection to the target service for this client.
	targetConnection *net.UDPConn
	log              logr.Logger
}

// handleUDPCleanup stops the UDP forwarder associated with the given UnDyingProxy.
// It signals the forwarder to close, closes the main listener connection, cleans up
// any active client connections, removes the forwarder from the global map, and
// triggers the cleanup of the associated Service port.
// It returns true if ctrl.Result and error should be returned to the caller,
// false if the reconciliation should continue.
//
//nolint:unparam
func (r *UnDyingProxyReconciler) handleUDPCleanup(
	ctx context.Context,
	unDyingProxy *proxyv1alpha1.UnDyingProxy,
) (bool, ctrl.Result, error) {
	log := ctx.Value(ctxLogger{}).(logr.Logger).WithValues("protocol", "UDP")

	udpForwardersMux.Lock()
	forwarder, found := udpForwarders[unDyingProxy.Name]
	if !found {
		log.V(2).Info("UDP Forwarder was already stopped")
	} else {
		go func() { forwarder.closeChan <- struct{}{} }()
		err := forwarder.listenerConnection.Close()
		if err != nil && !errors.Is(err, net.ErrClosed) {
			log.Error(err, "Failed to close UDP listenerConnection")
		}
		log.V(2).Info("UDP Forwarder is now stopped")
	}
	udpForwardersMux.Unlock()

	if r.UDPServiceToManage != "" {
		err := r.cleanupServiceForUnDyingProxy(ctx, unDyingProxy, v1.ProtocolUDP)
		if err != nil {
			log.Error(err, "Failed to cleanup Service for UnDyingProxy")
			mOperatorErrorsTotal.WithLabelValues("FailedServiceCleanup").Inc()
			return true, ctrl.Result{}, err
		}
		log.V(2).Info("Service for UnDyingProxy is now cleaned up")
	}

	return false, ctrl.Result{}, nil
}

// handleUDP ensures the UDP forwarder for the given UnDyingProxy is running.
// It validates configuration (UDPBufferBytes). If a forwarder doesn't exist,
// it calls setupUDPForwarder to create and start one. It also ensures the
// associated Kubernetes Service port is correctly configured.
// It returns true if ctrl.Result and error should be returned to the caller,
// false if the reconciliation should continue.
//
//nolint:unparam
func (r *UnDyingProxyReconciler) handleUDP(
	ctx context.Context,
	unDyingProxy *proxyv1alpha1.UnDyingProxy,
) (bool, ctrl.Result, error) {
	log := ctx.Value(ctxLogger{}).(logr.Logger).WithValues("protocol", "UDP")

	// TODO move this to object validation
	if r.UDPBufferBytes == 0 {
		return true, ctrl.Result{}, errors.New("UDPBufferBytes must be non-zero")
	}

	udpForwardersMux.Lock()
	_, ok := udpForwarders[unDyingProxy.Name]
	if ok {
		log.V(2).Info("UDP Forwarder already running")
	} else {
		forwarder, err := setupUDPForwarder(unDyingProxy, r.UDPBufferBytes, r.UDPSocketReceiveBufferBytes)
		if err != nil {
			udpForwardersMux.Unlock()
			mOperatorErrorsTotal.WithLabelValues("FailedSetupUDPForwarder").Inc()
			log.Error(err, "Failed to setup Forwarder")
			return true, ctrl.Result{}, err
		}
		log.V(2).Info("UDP Forwarder is now running")
		udpForwarders[unDyingProxy.Name] = forwarder
	}
	udpForwardersMux.Unlock()

	if r.UDPServiceToManage != "" {
		err := r.manageServiceForUnDyingProxy(ctx, unDyingProxy, v1.ProtocolUDP)
		if err != nil {
			mOperatorErrorsTotal.WithLabelValues("FailedManageUDPService").Inc()
			log.Error(err, "Failed to manage Service for UnDyingProxy")
			return true, ctrl.Result{}, err
		}

		log.V(2).Info("Service for UnDyingProxy is up to date")
	}

	return false, ctrl.Result{}, nil
}

// setupUDPForwarder creates and starts a new UDP forwarder for an UnDyingProxy.
// It resolves listen and target UDP addresses, creates the main listening UDP connection,
// initializes the udpForwarder struct with timeouts and buffer size, starts the
// forwardUDPClientsToTarget goroutine, and increments the running forwarder metric.
// It runs once per UnDyingProxy with a UDP configuration.
func setupUDPForwarder(
	unDyingProxy *proxyv1alpha1.UnDyingProxy,
	udpBufferBytes int,
	socketReceiveBufferBytes int,
) (*udpForwarder, error) {
	// TODO re-resolve DNS occasionally or on error

	listenAddressStr := fmt.Sprintf(":%d", unDyingProxy.Spec.UDP.ListenPort)
	listenAddress, err := net.ResolveUDPAddr("udp", listenAddressStr)
	if err != nil {
		mUDPForwardingErrorsTotal.WithLabelValues("ResolveListenAddress").Inc()
		return nil, fmt.Errorf("failed to resolve listen address: %w", err)
	}

	targetAddressStr := fmt.Sprintf("%s:%d", unDyingProxy.Spec.UDP.TargetHost, unDyingProxy.Spec.UDP.TargetPort)
	targetAddress, err := net.ResolveUDPAddr("udp", targetAddressStr)
	if err != nil {
		mUDPForwardingErrorsTotal.WithLabelValues("ResolveTargetAddress").Inc()
		return nil, fmt.Errorf("failed to resolve target address: %w", err)
	}

	log := ctrl.Log.WithName("udpForwarder").WithValues(
		"name", unDyingProxy.Name,
		"protocol", "UDP",
	)

	listenerConnection, err := net.ListenUDP("udp", listenAddress)
	if err != nil {
		mUDPForwardingErrorsTotal.WithLabelValues("Listen").Inc()
		return nil, fmt.Errorf("failed to listen on port %d: %w", unDyingProxy.Spec.UDP.ListenPort, err)
	}

	readTimeoutSeconds := unDyingProxy.Spec.UDP.ReadTimeoutSeconds
	// default to 30 seconds
	if readTimeoutSeconds == 0 {
		readTimeoutSeconds = 30
	}
	writeTimeoutSeconds := unDyingProxy.Spec.UDP.WriteTimeoutSeconds
	// default to 5 seconds
	if writeTimeoutSeconds == 0 {
		writeTimeoutSeconds = 5
	}

	forwarder := &udpForwarder{
		name:               unDyingProxy.Name,
		closeChan:          make(chan struct{}),
		listenAddress:      listenAddress,
		targetAddress:      targetAddress,
		listenerConnection: listenerConnection,
		writeTimeout:       time.Duration(writeTimeoutSeconds) * time.Second,
		readTimeout:        time.Duration(readTimeoutSeconds) * time.Second,
		udpBufferBytes:     udpBufferBytes,

		socketReceiveBufferBytes: socketReceiveBufferBytes,
		log:                      log,
	}

	setUDPReceiveBuffer(log, listenerConnection, socketReceiveBufferBytes)
	enableUDPDropCounting(log, listenerConnection)

	go forwardUDPClientsToTarget(forwarder)
	mUDPForwardersRunning.Inc()

	return forwarder, nil
}

// forwardUDPClientsToTarget runs in a dedicated goroutine for each UDP forwarder.
// It continuously reads packets from the main listenerConnection. For each packet received:
//  1. It identifies the client address.
//  2. If it's a new client, it calls setupUDPClient to establish a target connection
//     and start a forwardUDPTargetToClient goroutine for that client.
//  3. It forwards the received packet to the appropriate target connection.
//
// It handles listener closure and errors during reads/writes.
func forwardUDPClientsToTarget(
	forwarder *udpForwarder,
) {
	log := forwarder.log.WithValues(
		"direction", "fromClientsToTarget",
		"listen", forwarder.listenAddress.String(),
		"target", forwarder.targetAddress.String(),
	)

	defer shutdownUDPClientsToTargetForwarder(forwarder)

	data := make([]byte, forwarder.udpBufferBytes)
	controlData := make([]byte, udpDropCountControlBytes)
	drops := newSocketDropTracker(forwarder.name, "fromClientsToTarget")

	// this loops runs once for every packet forwarded from a client to the target
	for {
		select {
		case <-forwarder.closeChan:
			return
		default:
			// block indefinitely until a packet is received
			numBytesRead, controlBytesRead, flags, clientAddr, readErr := forwarder.listenerConnection.ReadMsgUDP(data, controlData)
			drops.observe(controlData[:controlBytesRead])

			// track each client that connects to the listenAddress by clientAddrStr
			clientAddrStr := clientAddr.String()

			// 'Callers should always process the n > 0 bytes returned before considering the error err.'
			if numBytesRead > 0 {
				observeUDPRead(log, forwarder, "fromClientsToTarget", numBytesRead, flags)

				var client *udpClient
				if existing, found := forwarder.clients.Load(clientAddrStr); found {
					client = existing.(*udpClient)
				} else {
					log.V(2).Info("New client connected", "client", clientAddr.String())
					var err error
					client, err = setupUDPClient(forwarder, clientAddr)
					if err != nil {
						log.V(1).Error(err, "Error connecting to target")
						// continue sending more packets when the target can't be dialed
						continue
					}
				}

				// extend the client's idle timeout, which ends forwardUDPTargetToClient when reached
				err := client.targetConnection.SetReadDeadline(time.Now().Add(forwarder.readTimeout))
				if err != nil {
					mUDPForwardingErrorsTotal.WithLabelValues("SetReadDeadlineClientToTarget").Inc()
					log.V(1).Error(err, "Error refreshing target read deadline")
				}

				err = client.targetConnection.SetWriteDeadline(time.Now().Add(forwarder.writeTimeout))
				if err != nil {
					mUDPForwardingErrorsTotal.WithLabelValues("SetWriteDeadlineClientToTarget").Inc()
					log.Error(err, "Error setting write deadline client to target")
				}

				numBytesWritten, err := client.targetConnection.Write(data[:numBytesRead])
				if err != nil {
					mUDPForwardingErrorsTotal.WithLabelValues("WriteToTarget").Inc()
					log.V(1).Error(err, "Error writing to target")
					continue
				}

				mUDPFromClientsToTargetBytesTotal.WithLabelValues(forwarder.name).Add(float64(numBytesWritten))
			}

			if readErr != nil {
				// ignore if listener is closed, this happens all the time from timeouts and is normal
				if !errors.Is(readErr, net.ErrClosed) {
					mUDPForwardingErrorsTotal.WithLabelValues("ReadFromClient").Inc()
					log.V(1).Error(readErr, "reading from listener")
				}
			}
		}
	}
}

// shutdownUDPClientsToTargetForwarder handles the cleanup when the forwardUDPClientsToTarget goroutine exits.
// It closes all active client target connections, removes the forwarder from the global map,
// and decrements the running forwarder metric.
func shutdownUDPClientsToTargetForwarder(
	forwarder *udpForwarder,
) {
	log := forwarder.log
	log.V(1).Info("Shutting down UDP client-to-target forwarder")

	udpForwardersMux.Lock()

	forwarder.clients.Range(func(_, value any) bool {
		udpClient := value.(*udpClient)
		err := udpClient.targetConnection.Close()
		if err != nil && !errors.Is(err, net.ErrClosed) {
			log.Error(err, "Failed to close UDP client's targetConnection")
		}
		log.V(2).Info("Closed UDP client's targetConnection: " + udpClient.clientAddress.String())

		return true
	})

	delete(udpForwarders, forwarder.name)
	udpForwardersMux.Unlock()
	mUDPForwardersRunning.Dec()

	log.V(1).Info("UDP Forwarder is now stopped")
}

// setupUDPClient creates a dedicated UDP connection to the target service for a new client.
// It dials the target address, creates the udpClient struct, adds it to the forwarder's
// clients map, increments the connected clients metric, and starts the
// forwardUDPTargetToClient goroutine for handling packets back from the target.
func setupUDPClient(
	forwarder *udpForwarder,
	clientAddr *net.UDPAddr,
) (*udpClient, error) {
	log := forwarder.log.WithValues(
		"target", forwarder.targetAddress.String(),
		"client", clientAddr.String(),
	)

	targetConnection, err := net.DialUDP("udp", nil, forwarder.targetAddress)
	if err != nil {
		mUDPForwardingErrorsTotal.WithLabelValues("DialUDPTarget").Inc()
		return nil, err
	}

	setUDPReceiveBuffer(log.V(1), targetConnection, forwarder.socketReceiveBufferBytes)
	enableUDPDropCounting(log, targetConnection)

	udpClient := &udpClient{
		clientAddress:    clientAddr,
		targetConnection: targetConnection,
		log:              log.WithName("udpClient"),
	}
	forwarder.clients.Store(clientAddr.String(), udpClient)
	mUDPClientsConnected.WithLabelValues(forwarder.name).Inc()

	go forwardUDPTargetToClient(forwarder, udpClient)

	log.V(1).Info("Successfully set up UDP client")

	return udpClient, nil
}

// forwardUDPTargetToClient runs in a dedicated goroutine for each connected UDP client.
// It continuously reads packets from the client's dedicated targetConnection.
// For each packet received from the target, it forwards it back to the original client
// using the main listenerConnection and the client's address.
// It uses read/write deadlines to handle timeouts and connection cleanup.
func forwardUDPTargetToClient(
	forwarder *udpForwarder,
	udpClient *udpClient,
) {
	log := udpClient.log.WithValues("direction", "fromTargetToClient")

	defer shutdownUDPTargetToClientForwarder(forwarder, udpClient)

	data := make([]byte, forwarder.udpBufferBytes)
	controlData := make([]byte, udpDropCountControlBytes)
	drops := newSocketDropTracker(forwarder.name, "fromTargetToClient")

	// the read deadline is refreshed by forwardUDPClientsToTarget on each packet from the client
	for {
		// block until packet received, deadline reached, or connection closed
		numBytesRead, controlBytesRead, flags, _, readErr := udpClient.targetConnection.ReadMsgUDP(data, controlData)
		drops.observe(controlData[:controlBytesRead])
		// 'Callers should always process the n > 0 bytes returned before considering the error err.'
		if numBytesRead > 0 {
			observeUDPRead(log, forwarder, "fromTargetToClient", numBytesRead, flags)

			err := forwarder.listenerConnection.SetWriteDeadline(time.Now().Add(forwarder.writeTimeout))
			if err != nil {
				mUDPForwardingErrorsTotal.WithLabelValues("SetWriteDeadlineTargetToClient").Inc()
				log.Error(err, "Error setting write deadline")
				return
			}
			numBytesWritten, err := forwarder.listenerConnection.WriteToUDP(data[:numBytesRead], udpClient.clientAddress)
			mUDPFromTargetToClientsBytesTotal.WithLabelValues(forwarder.name).Add(float64(numBytesWritten))
			if err != nil {
				mUDPForwardingErrorsTotal.WithLabelValues("WriteToClient").Inc()
				log.Error(err, "Failed to forward packet to client", "clientAddr", udpClient.clientAddress.String())
				return
			}
		}

		if readErr != nil {
			if !errors.Is(readErr, net.ErrClosed) && !errors.Is(readErr, os.ErrDeadlineExceeded) {
				mUDPForwardingErrorsTotal.WithLabelValues("ReadFromTarget").Inc()
				log.Error(readErr, "Error reading from target")
			}

			return
		}
	}
}

// shutdownUDPTargetToClientForwarder handles the cleanup when a forwardUDPTargetToClient goroutine exits
// (e.g., due to read timeout or error).
// It closes the client's targetConnection, removes the client from the forwarder's clients map,
// and decrements the connected clients metric.
func shutdownUDPTargetToClientForwarder(
	forwarder *udpForwarder,
	udpClient *udpClient,
) {
	log := udpClient.log
	log.V(1).Info("Shutting down UDP target-to-client forwarder", "clientAddr", udpClient.clientAddress.String())

	err := udpClient.targetConnection.Close()
	if err != nil && !errors.Is(err, net.ErrClosed) {
		log.Error(err, "Error closing UDP targetConnection")
	}

	forwarder.clients.Delete(udpClient.clientAddress.String())

	log.V(1).Info("Cleaned up UDP client: " + udpClient.clientAddress.String())

	mUDPClientsConnected.WithLabelValues(forwarder.name).Dec()
}

// observeUDPRead records the size of a received datagram, and counts it if the
// kernel truncated it to fit the read buffer (MSG_TRUNC).
func observeUDPRead(
	log logr.Logger,
	forwarder *udpForwarder,
	direction string,
	numBytesRead int,
	flags int,
) {
	mUDPPacketSizeBytes.WithLabelValues(forwarder.name, direction).Observe(float64(numBytesRead))

	if flags&syscall.MSG_TRUNC != 0 {
		mUDPTruncatedPacketsTotal.WithLabelValues(forwarder.name, direction).Inc()
		log.V(1).Info("UDP datagram truncated, increase --udp-buffer-bytes",
			"direction", direction,
			"bufferBytes", forwarder.udpBufferBytes,
		)
	}
}

// setUDPReceiveBuffer requests a receive buffer of wantBytes on conn, and logs
// the size the kernel granted, since Linux caps it at net.core.rmem_max.
func setUDPReceiveBuffer(log logr.Logger, conn *net.UDPConn, wantBytes int) {
	if wantBytes <= 0 {
		return
	}

	err := conn.SetReadBuffer(wantBytes)
	if err != nil {
		mUDPForwardingErrorsTotal.WithLabelValues("SetReadBuffer").Inc()
		log.Error(err, "Failed to set UDP socket receive buffer", "wantBytes", wantBytes)

		return
	}

	gotBytes, err := udpReceiveBufferBytes(conn)
	if err != nil {
		log.Error(err, "Failed to read back UDP socket receive buffer")

		return
	}

	// Linux reports double the requested value to account for bookkeeping overhead.
	if gotBytes/2 < wantBytes {
		log.Info("UDP socket receive buffer capped by the kernel, raise net.core.rmem_max",
			"wantBytes", wantBytes,
			"gotBytes", gotBytes/2,
		)

		return
	}

	log.Info("Set UDP socket receive buffer", "bytes", wantBytes)
}

// udpReceiveBufferBytes returns the kernel's SO_RCVBUF value for conn.
func udpReceiveBufferBytes(conn *net.UDPConn) (int, error) {
	rawConn, err := conn.SyscallConn()
	if err != nil {
		return 0, err
	}

	var size int
	var sockErr error
	err = rawConn.Control(func(fd uintptr) {
		size, sockErr = syscall.GetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_RCVBUF)
	})
	if err != nil {
		return 0, err
	}

	return size, sockErr
}
