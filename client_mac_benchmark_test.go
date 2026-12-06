package gotdx

import (
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func benchmarkMACKlineServer(tb testing.TB, bars int) (addr string, stop func()) {
	tb.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		tb.Fatalf("listen failed: %v", err)
	}
	body := make([]byte, 33+bars*36)
	binary.LittleEndian.PutUint16(body[27:29], uint16(bars))
	for i := 0; i < bars; i++ {
		pos := 33 + i*36
		binary.LittleEndian.PutUint32(body[pos:pos+4], 20261204)
	}
	var handled atomic.Int64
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
					if _, err := conn.Write(append(fakeRespHeader(seq, method, uint16(len(body))), body...)); err != nil {
						return
					}
					handled.Add(1)
				}
			}(conn)
		}
	}()
	tb.Cleanup(func() {
		_ = ln.Close()
	})
	return ln.Addr().String(), func() {
		_ = ln.Close()
	}
}

func waitBenchmarkPool(tb testing.TB, client *Client, want int) {
	tb.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		stats := client.PoolStats()
		if stats.Idle >= want {
			return
		}
		if time.Now().After(deadline) {
			tb.Fatalf("pool not filled: %+v", stats)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func benchmarkMACSymbolBars(b *testing.B, guard bool) {
	addr, stop := benchmarkMACKlineServer(b, 240)
	defer stop()
	opts := []Option{
		WithMacTCPAddress(addr),
		WithPoolSize(120),
		WithTimeoutSec(5),
	}
	if !guard {
		opts = append(opts, WithGuardDisabled(true))
	}
	client := NewMAC(opts...)
	if err := client.ConnectMAC(); err != nil {
		b.Fatalf("ConnectMAC: %v", err)
	}
	defer client.Disconnect()
	waitBenchmarkPool(b, client, 120)

	codes := make([]string, 736)
	for i := range codes {
		codes[i] = fmt.Sprintf("%06d", i+1)
	}
	var next atomic.Int64
	b.ReportAllocs()
	b.ResetTimer()
	var wg sync.WaitGroup
	for worker := 0; worker < 120; worker++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				idx := next.Add(1) - 1
				if idx >= int64(b.N) {
					return
				}
				_, _ = client.MACSymbolBars(0, codes[idx%int64(len(codes))], 4, 1, 0, 240, 0)
			}
		}()
	}
	wg.Wait()
}

func BenchmarkMACSymbolBarsPool120Guard(b *testing.B) {
	benchmarkMACSymbolBars(b, true)
}

func BenchmarkMACSymbolBarsPool120NoGuard(b *testing.B) {
	benchmarkMACSymbolBars(b, false)
}
