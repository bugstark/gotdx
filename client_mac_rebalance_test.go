package gotdx

import (
	"encoding/binary"
	"io"
	"net"
	"testing"
	"time"

	"github.com/bensema/gotdx/proto"
)

func fakeMACKlineServer(t *testing.T, delay time.Duration) (addr string, stop func()) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen failed: %v", err)
	}
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				for {
					header := make([]byte, 12)
					if _, err := io.ReadFull(conn, header); err != nil {
						return
					}
					seq := binary.LittleEndian.Uint32(header[1:5])
					pkgLen := binary.LittleEndian.Uint16(header[8:10])
					method := binary.LittleEndian.Uint16(header[10:12])
					payloadLen := 0
					if pkgLen > 2 {
						payloadLen = int(pkgLen - 2)
					}
					if _, err := io.ReadFull(conn, make([]byte, payloadLen)); err != nil {
						return
					}
					body := []byte(nil)
					if method == proto.KMSG_MACSYMBOLBARS {
						time.Sleep(delay)
						// 33 字节头部、零条 K 线：足以通过业务探活解析。
						body = make([]byte, 33)
					}
					if _, err := conn.Write(append(fakeRespHeader(seq, method, uint16(len(body))), body...)); err != nil {
						return
					}
				}
			}(conn)
		}
	}()
	return ln.Addr().String(), func() { _ = ln.Close() }
}

// 当前主机已经最快时，池内残留的慢主机连接也必须被收敛掉；
// 连接池实际切换后，旧主机触发的熔断状态需要同步清零。
func TestRebalanceCleansMixedPoolOnCurrentFastestAndResetsGuards(t *testing.T) {
	aAddr, aStop := fakeMACKlineServer(t, 0)
	defer aStop()
	bAddr, bStop := fakeMACKlineServer(t, 120*time.Millisecond)
	defer bStop()

	c := NewMAC(
		WithMacTCPAddress(aAddr),
		WithMacTCPAddressPool(bAddr),
		WithTimeoutSec(2),
		WithPoolSize(2),
	)
	pcA, _, err := c.buildPoolConn(aAddr)
	if err != nil {
		t.Fatalf("build conn A failed: %v", err)
	}
	pcB, _, err := c.buildPoolConn(bAddr)
	if err != nil {
		t.Fatalf("build conn B failed: %v", err)
	}

	guard := c.guardFor(proto.KMSG_MACSYMBOLBARS)
	guard.failThreshold = 1
	guard.afterFailure()

	c.mu.Lock()
	c.pool = []*pooledConn{pcA, pcB}
	c.lastReachable = []string{aAddr, bAddr}
	c.hostHealth = map[string]*hostHealth{
		aAddr: {samples: []time.Duration{5 * time.Millisecond, 5 * time.Millisecond, 5 * time.Millisecond}, ewma: 5 * time.Millisecond},
		bAddr: {samples: []time.Duration{50 * time.Millisecond, 50 * time.Millisecond, 50 * time.Millisecond}, ewma: 50 * time.Millisecond},
	}
	c.mu.Unlock()

	c.rebalancePool(true)

	c.mu.Lock()
	pool := append([]*pooledConn(nil), c.pool...)
	c.mu.Unlock()
	if len(pool) != 2 {
		t.Fatalf("want pool of 2, got %d", len(pool))
	}
	for _, pc := range pool {
		if pc.addr != aAddr {
			t.Fatalf("mixed pool not cleaned: connection=%s want=%s", pc.addr, aAddr)
		}
	}
	if !guard.before() {
		t.Fatal("连接池收敛后应重置旧主机熔断状态")
	}
}
