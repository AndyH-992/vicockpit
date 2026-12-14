package main

import (
	"encoding/binary"
	"io"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// modbusRegister addresses a register of the fake device: unit, function code, register
type modbusRegister struct{ unit, function, register int }

// fakeModbusServer answers Modbus TCP read requests from regs; a register it does not have gives exception 2.
// It returns its address and the number of requests it answered.
func fakeModbusServer(t *testing.T, regs map[modbusRegister]uint16) (string, *atomic.Int32) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	var requests atomic.Int32
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				for {
					req := make([]byte, 12)
					if _, err := io.ReadFull(c, req); err != nil {
						return
					}
					requests.Add(1)
					unit, function := req[6], req[7]
					start, count := binary.BigEndian.Uint16(req[8:]), binary.BigEndian.Uint16(req[10:])
					pdu := []byte{function, byte(2 * count)}
					for i := range int(count) {
						v, ok := regs[modbusRegister{int(unit), int(function), int(start) + i}]
						if !ok {
							pdu = []byte{function | 0x80, 2}
							break
						}
						pdu = binary.BigEndian.AppendUint16(pdu, v)
					}
					resp := make([]byte, 7, 7+len(pdu))
					copy(resp, req[:4])
					binary.BigEndian.PutUint16(resp[4:], uint16(len(pdu)+1))
					resp[6] = unit
					c.Write(append(resp, pdu...))
				}
			}(conn)
		}
	}()
	return ln.Addr().String(), &requests
}

func TestScriptModbus(t *testing.T) {
	addr, requests := fakeModbusServer(t, map[modbusRegister]uint16{
		// SMA (unit 3): power s32 -1234, energy u64
		{3, 3, 30775}: 0xFFFF, {3, 3, 30776}: 0xFB2E,
		{3, 3, 30513}: 0x0000, {3, 3, 30514}: 0x001C, {3, 3, 30515}: 0xBE99, {3, 3, 30516}: 0x1A14,
		{3, 3, 100}: 42,
		{3, 3, 101}: 0xFFFB, // s16 -5
		{3, 3, 200}: 0x41AC, {3, 3, 201}: 0x0000, // f32 21.5
		{3, 3, 300}: 0x1170, {3, 3, 301}: 0x0001, // u32 70000, low word first
		{3, 3, 400}: 0x8000, {3, 3, 401}: 0x0000, // s32 "no value"
		{3, 4, 5016}: 7, // input register
		{1, 3, 100}: 1,  // standard unit
	})

	rc := testScriptRun(nil, time.Now())
	res := rc.run(`
let a = "` + addr + `";
[
  modbus(a, 30775, "s32", {"unit": 3}),
  modbus(a, 30775, "s32", {"unit": 3}),
  modbus(a, 30513, "u64", {"unit": 3}),
  modbus(a, 100, {"unit": 3}),
  modbus(a, 101, "s16", {"unit": 3}),
  modbus(a, 200, "f32", {"unit": 3}),
  modbus(a, 300, "u32le", {"unit": 3}),
  modbus(a, 400, "s32", {"unit": 3}) ?? "no value",
  modbus(a, 5016, "u16", {"unit": 3, "input": true}),
  modbus(a, 100),
  modbus(a, 999, "u16", {"unit": 3}) ?? "exception",
  modbus("127.0.0.1:1", 1) ?? "down"
]`)
	if res.Status != "ok" {
		t.Fatalf("status %s: %s", res.Status, res.Error)
	}
	want := `[-1234,-1234,123456789012,42,-5,21.5,70000,"no value",7,1,"exception","down"]`
	if got := toJSON(res.Result); got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
	// Every register once per run: 30775 is read only once
	if n := requests.Load(); n != 10 {
		t.Errorf("got %d requests, want 10", n)
	}
	logs := strings.Join(res.Logs, "\n")
	for _, want := range []string{"Register 400: Gerät meldet keinen Wert", "Register 999: Gerät meldet Fehler 2: Registeradresse ungültig", "127.0.0.1:1 Register 1"} {
		if !strings.Contains(logs, want) {
			t.Errorf("log should contain %q:\n%s", want, logs)
		}
	}

	// Programming errors stop the script
	for _, code := range []string{
		`modbus("http://192.168.1.30/", 1)`,
		`modbus("` + addr + `", 70000)`,
		`modbus("` + addr + `", 1.5)`,
		`modbus("` + addr + `", 65535, "u32")`,
		`modbus("` + addr + `", 1, "x32")`,
		`modbus("` + addr + `", 1, "u16le")`,
		`modbus("` + addr + `", 1, "u16", {"unit": 300})`,
		`modbus("` + addr + `", 1, "u16", {"input": "yes"})`,
		`modbus("` + addr + `", 1, "u16", {"port": 502})`,
		`modbus("` + addr + `", 1, "u16", "unit 3")`,
	} {
		if res := testScriptRun(nil, time.Now()).run(code); res.Status != "error" {
			t.Errorf("%s: expected error, got %s %v", code, res.Status, res.Result)
		}
	}
}

func TestModbusAddress(t *testing.T) {
	for in, want := range map[string]string{
		"192.168.1.30":      "192.168.1.30:502",
		" 192.168.1.30 ":    "192.168.1.30:502",
		"sma.fritz.box":     "sma.fritz.box:502",
		"192.168.1.30:1502": "192.168.1.30:1502",
		"fe80::1":           "[fe80::1]:502",
		"[fe80::1]":         "[fe80::1]:502",
		"[fe80::1]:1502":    "[fe80::1]:1502",
	} {
		if got := modbusAddress(in); got != want {
			t.Errorf("modbusAddress(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestModbusDecode(t *testing.T) {
	tests := []struct {
		words    []uint16
		typ      string
		lowFirst bool
		want     any
	}{
		{[]uint16{0xFFFF}, "u16", false, nil},
		{[]uint16{0xFFFE}, "u16", false, 65534.0},
		{[]uint16{0x8000}, "s16", false, nil},
		{[]uint16{0x8001}, "s16", false, -32767.0},
		{[]uint16{0xFFFF, 0xFFFF}, "u32", false, nil},
		{[]uint16{0x0001, 0x0000}, "u32", false, 65536.0},
		{[]uint16{0x0000, 0x0001}, "u32", true, 65536.0},
		{[]uint16{0xFFFF, 0xFFFF, 0xFFFF, 0xFFFE}, "s64", false, -2.0},
		{[]uint16{0x8000, 0, 0, 0}, "s64", false, nil},
		{[]uint16{0x7FC0, 0x0000}, "f32", false, nil}, // NaN
		{[]uint16{0x0000, 0xC1AC}, "f32", true, -21.5},
	}
	for _, tt := range tests {
		if got := modbusDecode(tt.words, tt.typ, tt.lowFirst); got != tt.want {
			t.Errorf("modbusDecode(%04x, %s, %v) = %v, want %v", tt.words, tt.typ, tt.lowFirst, got, tt.want)
		}
	}
}
