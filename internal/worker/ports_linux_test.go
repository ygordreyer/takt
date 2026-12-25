package worker

import (
	"encoding/binary"
	"testing"
)

func TestParseProcNetTCP(t *testing.T) {
	if binary.NativeEndian.Uint16([]byte{1, 0}) != 1 {
		t.Skip("the lines below are a little-endian machine's")
	}
	socks := parseProcNetTCP(`  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode
   0: 0100007F:0BB8 00000000:0000 0A 00000000:00000000 00:00000000 00000000  1000        0 11 1 0000000000000000 100 0 0 10 0
   1: 0100007F:0BB8 0100007F:D431 01 00000000:00000000 00:00000000 00000000  1000        0 12 1 0000000000000000 20 4 30 10 -1
   2: 00000000000000000000000001000000:1538 00000000000000000000000000000000:0000 0A 00000000:00000000 00:00000000 00000000  1000        0 13 1 0000000000000000 100 0 0 10 0
   3: 0000000000000000FFFF00000100007F:0050 00000000000000000000000000000000:0000 0A 00000000:00000000 00:00000000 00000000  1000        0 14 1 0000000000000000 100 0 0 10 0
`)
	want := map[string]string{"11": "127.0.0.1:3000", "13": "[::1]:5432", "14": "127.0.0.1:80"}
	if len(socks) != len(want) {
		t.Fatalf("%v", socks)
	}
	for inode, addr := range want {
		if socks[inode].String() != addr {
			t.Errorf("%s: %s, want %s", inode, socks[inode], addr)
		}
	}
}
