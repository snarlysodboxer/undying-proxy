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
	"bufio"
	"encoding/binary"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
	"syscall"

	"github.com/go-logr/logr"
	"github.com/prometheus/client_golang/prometheus"
)

// procNetSNMPPath holds the network namespace's protocol counters.
const procNetSNMPPath = "/proc/net/snmp"

// kernelUDPCounters maps /proc/net/snmp Udp field names to metric descriptions.
var kernelUDPCounters = []struct {
	field string
	desc  *prometheus.Desc
}{
	{"InDatagrams", prometheus.NewDesc("undying_proxy_kernel_udp_in_datagrams_total",
		"UDP datagrams delivered to sockets in the proxy's network namespace (from /proc/net/snmp)", nil, nil)},
	{"OutDatagrams", prometheus.NewDesc("undying_proxy_kernel_udp_out_datagrams_total",
		"UDP datagrams sent from the proxy's network namespace (from /proc/net/snmp)", nil, nil)},
	{"InErrors", prometheus.NewDesc("undying_proxy_kernel_udp_in_errors_total",
		"UDP datagrams that could not be delivered, including receive buffer overflows (from /proc/net/snmp)", nil, nil)},
	{"RcvbufErrors", prometheus.NewDesc("undying_proxy_kernel_udp_rcvbuf_errors_total",
		"UDP datagrams dropped because a socket receive buffer was full (from /proc/net/snmp)", nil, nil)},
	{"SndbufErrors", prometheus.NewDesc("undying_proxy_kernel_udp_sndbuf_errors_total",
		"UDP datagrams dropped because a socket send buffer was full (from /proc/net/snmp)", nil, nil)},
	{"NoPorts", prometheus.NewDesc("undying_proxy_kernel_udp_no_ports_total",
		"UDP datagrams received for a port with no listening socket (from /proc/net/snmp)", nil, nil)},
}

// kernelUDPCollector exports the network namespace's UDP counters from
// /proc/net/snmp at scrape time. These include datagrams the kernel dropped
// before the proxy could read them.
type kernelUDPCollector struct {
	path string
}

// Describe implements prometheus.Collector.
func (c *kernelUDPCollector) Describe(ch chan<- *prometheus.Desc) {
	for _, counter := range kernelUDPCounters {
		ch <- counter.desc
	}
}

// Collect implements prometheus.Collector. Read failures are counted and the
// metrics omitted, rather than failing the whole scrape.
func (c *kernelUDPCollector) Collect(ch chan<- prometheus.Metric) {
	values, err := readKernelUDPCounters(c.path)
	if err != nil {
		mUDPForwardingErrorsTotal.WithLabelValues("ReadProcNetSNMP").Inc()

		return
	}

	for _, counter := range kernelUDPCounters {
		value, ok := values[counter.field]
		if !ok {
			continue
		}
		ch <- prometheus.MustNewConstMetric(counter.desc, prometheus.CounterValue, value)
	}
}

// readKernelUDPCounters parses the Udp header and value lines of /proc/net/snmp
// into a map of field name to value.
func readKernelUDPCounters(path string) (map[string]float64, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()

	var header []string
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) == 0 || fields[0] != "Udp:" {
			continue
		}
		if header == nil {
			header = fields
			continue
		}
		if len(fields) != len(header) {
			return nil, fmt.Errorf("%s: Udp header has %d fields but values have %d", path, len(header), len(fields))
		}

		values := make(map[string]float64, len(header)-1)
		for i := 1; i < len(header); i++ {
			value, err := strconv.ParseFloat(fields[i], 64)
			if err != nil {
				return nil, fmt.Errorf("%s: parsing Udp %s: %w", path, header[i], err)
			}
			values[header[i]] = value
		}

		return values, nil
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}

	return nil, fmt.Errorf("%s: no Udp counters found", path)
}

// udpDropCountControlBytes is the size of the socket control data buffer that
// receives the SO_RXQ_OVFL drop count, a uint32.
var udpDropCountControlBytes = syscall.CmsgSpace(4)

// enableUDPDropCounting enables SO_RXQ_OVFL on conn, so the kernel includes the
// socket's cumulative drop count in the control data of received datagrams.
func enableUDPDropCounting(log logr.Logger, conn *net.UDPConn) {
	rawConn, err := conn.SyscallConn()
	if err == nil {
		var sockErr error
		err = rawConn.Control(func(fd uintptr) {
			sockErr = syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_RXQ_OVFL, 1)
		})
		if err == nil {
			err = sockErr
		}
	}
	if err != nil {
		mUDPForwardingErrorsTotal.WithLabelValues("EnableDropCounting").Inc()
		log.Error(err, "Failed to enable UDP socket drop counting")
	}
}

// socketDropTracker converts a socket's cumulative SO_RXQ_OVFL drop count into
// increments of a forwarder's drop counter. It is not safe for concurrent use.
type socketDropTracker struct {
	lastDrops uint32
	counter   prometheus.Counter
}

// newSocketDropTracker returns a tracker for the given forwarder and direction.
func newSocketDropTracker(forwarderName, direction string) *socketDropTracker {
	return &socketDropTracker{
		counter: mUDPSocketDropsTotal.WithLabelValues(forwarderName, direction),
	}
}

// observe records any increase in the drop count carried in controlData, as
// returned by ReadMsgUDP. The kernel omits the count until it is non-zero.
func (t *socketDropTracker) observe(controlData []byte) {
	if len(controlData) == 0 {
		return
	}

	messages, err := syscall.ParseSocketControlMessage(controlData)
	if err != nil {
		mUDPForwardingErrorsTotal.WithLabelValues("ParseDropCount").Inc()

		return
	}

	for _, message := range messages {
		if message.Header.Level != syscall.SOL_SOCKET || message.Header.Type != syscall.SO_RXQ_OVFL || len(message.Data) < 4 {
			continue
		}

		drops := binary.NativeEndian.Uint32(message.Data)
		// unsigned subtraction handles the counter wrapping
		if delta := drops - t.lastDrops; delta > 0 {
			t.counter.Add(float64(delta))
		}
		t.lastDrops = drops
	}
}
