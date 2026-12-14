package main

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand/v2"
	"net"
	"strings"
	"time"
)

// Modbus TCP for scripts: reads registers of inverters, meters and batteries in the home network (SMA, Fronius,
// Kostal, ...), only reading. A device that cannot be reached, answers with an exception or reports "no value"
// yields nil and a log line, like httpGet.

const scriptModbusTimeout = 5 * time.Second

// modbusTypes: number of 16-bit registers per type
var modbusTypes = map[string]int{"u16": 1, "s16": 1, "u32": 2, "s32": 2, "f32": 2, "u64": 4, "s64": 4}

// modbusExceptions are the exception codes of the Modbus specification
var modbusExceptions = map[byte]string{
	1:    "Funktion nicht unterstützt",
	2:    "Registeradresse ungültig",
	3:    "Wert ungültig",
	4:    "Gerätefehler",
	5:    "Anfrage angenommen, dauert noch",
	6:    "Gerät beschäftigt",
	0x0A: "Gateway: kein Weg zum Gerät",
	0x0B: "Gateway: Gerät antwortet nicht",
}

// modbusAddress adds the standard port 502 if the address has none
func modbusAddress(address string) string {
	address = strings.TrimSpace(address)
	if _, _, err := net.SplitHostPort(address); err == nil {
		return address
	}
	return net.JoinHostPort(strings.Trim(address, "[]"), "502")
}

// modbusRead reads count registers starting at register with function code 3 (holding) or 4 (input)
func modbusRead(ctx context.Context, address string, unit, function byte, register, count uint16) ([]uint16, error) {
	ctx, cancel := context.WithTimeout(ctx, scriptModbusTimeout)
	defer cancel()
	conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", address)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	if deadline, ok := ctx.Deadline(); ok {
		conn.SetDeadline(deadline)
	}

	transaction := uint16(rand.N(1 << 16))
	req := make([]byte, 12)
	binary.BigEndian.PutUint16(req[0:], transaction)
	binary.BigEndian.PutUint16(req[2:], 0) // protocol: Modbus
	binary.BigEndian.PutUint16(req[4:], 6) // unit, function, register, count
	req[6], req[7] = unit, function
	binary.BigEndian.PutUint16(req[8:], register)
	binary.BigEndian.PutUint16(req[10:], count)
	if _, err := conn.Write(req); err != nil {
		return nil, err
	}

	header := make([]byte, 7)
	if _, err := io.ReadFull(conn, header); err != nil {
		return nil, fmt.Errorf("keine Antwort: %w", err)
	}
	length := binary.BigEndian.Uint16(header[4:])
	if binary.BigEndian.Uint16(header[0:]) != transaction || binary.BigEndian.Uint16(header[2:]) != 0 || length < 3 || length > 254 {
		return nil, errors.New("ungültige Antwort, ist das ein Modbus-TCP-Gerät?")
	}
	pdu := make([]byte, length-1)
	if _, err := io.ReadFull(conn, pdu); err != nil {
		return nil, fmt.Errorf("Antwort unvollständig: %w", err)
	}
	if pdu[0] == function|0x80 {
		if name, ok := modbusExceptions[pdu[1]]; ok {
			return nil, fmt.Errorf("Gerät meldet Fehler %d: %s", pdu[1], name)
		}
		return nil, fmt.Errorf("Gerät meldet Fehler %d", pdu[1])
	}
	if pdu[0] != function || int(pdu[1]) != 2*int(count) || len(pdu) != 2+2*int(count) {
		return nil, errors.New("ungültige Antwort")
	}
	words := make([]uint16, count)
	for i := range words {
		words[i] = binary.BigEndian.Uint16(pdu[2+2*i:])
	}
	return words, nil
}

// modbusDecode turns the registers into a number. Big-endian words (high word first) unless lowFirst.
// The values devices use for "no value" (SMA, SunSpec: 0x8000…, 0xFFFF… for unsigned, NaN) give nil.
func modbusDecode(words []uint16, typ string, lowFirst bool) any {
	var bits uint64
	for i := range words {
		w := words[i]
		if lowFirst {
			w = words[len(words)-1-i]
		}
		bits = bits<<16 | uint64(w)
	}
	switch typ {
	case "u16", "u32", "u64":
		if bits == math.MaxUint64>>(64-16*len(words)) {
			return nil
		}
		return float64(bits)
	case "s16", "s32", "s64":
		shift := 64 - 16*len(words)
		if bits == 1<<(16*len(words)-1) {
			return nil
		}
		return float64(int64(bits<<shift) >> shift)
	case "f32":
		f := math.Float32frombits(uint32(bits))
		if math.IsNaN(float64(f)) || math.IsInf(float64(f), 0) {
			return nil
		}
		return float64(f)
	}
	return nil
}

func scriptModbusFunction() scriptFunc {
	return scriptFunc{Name: "modbus", Category: "Externe Daten", Sig: "modbus(address, register[, type][, options])",
		Desc: "Liest ein Register eines Geräts im Heimnetz per Modbus TCP, z.B. Wechselrichter, Zähler oder Batterie (nur lesen, max. 5 s). " +
			"address: IP-Adresse oder Name, ohne Port gilt 502. register: Registeradresse wie im Modbus-Handbuch des Geräts " +
			"(zählt das Handbuch ab 1, eins abziehen). type: u16 (Standard), s16, u32, s32, u64, s64, f32; bei 32 und 64 Bit kommt das " +
			"höherwertige Wort zuerst, mit der Endung le (z.B. s32le) das niederwertige. options: {\"unit\": Geräte-ID, Standard 1 (SMA: 3), " +
			"\"input\": true liest Input-Register (Funktion 4) statt Holding-Register (Funktion 3)}. Gibt eine Zahl zurück, Faktoren wie 0.1 " +
			"im Skript anwenden. nil, wenn das Gerät nicht erreichbar ist, einen Fehler meldet oder „kein Wert“ (z.B. 0x80000000 bei s32, " +
			"nachts bei SMA), Grund im Log. Jedes Register wird pro Lauf nur einmal gelesen.",
		Example: "record(\"pv_leistung\", modbus(\"192.168.1.30\", 30775, \"s32\", {\"unit\": 3, \"input\": true}), \"W\")",
		Impl: func(rc *scriptRun, args []any) (any, error) {
			address, err := argStr(args, 0, "address")
			if err != nil {
				return nil, err
			}
			if strings.TrimSpace(address) == "" || strings.Contains(address, "/") {
				return nil, fmt.Errorf("modbus: address ist eine IP-Adresse oder ein Name, optional mit :Port, keine URL")
			}
			reg, err := argFloat(args, 1, "register")
			if err != nil {
				return nil, err
			}
			if reg < 0 || reg > 65535 || reg != math.Trunc(reg) {
				return nil, fmt.Errorf("modbus: register muss eine ganze Zahl von 0 bis 65535 sein")
			}
			typ := ""
			if len(args) > 2 {
				if _, isMap := args[2].(map[string]any); !isMap { // modbus(address, register, options) has no type
					if typ, err = argOptStr(args, 2, "type"); err != nil {
						return nil, err
					}
				}
			}
			typ = strings.ToLower(strings.TrimSpace(typ))
			if typ == "" {
				typ = "u16"
			}
			base, lowFirst := strings.CutSuffix(typ, "le")
			count, known := modbusTypes[base]
			if !known || (lowFirst && count == 1) {
				return nil, fmt.Errorf("modbus: unbekannter type %q, erlaubt: u16, s16, u32, s32, u64, s64, f32, bei 32/64 Bit auch mit le (z.B. u32le)", typ)
			}
			if int(reg)+count > 65536 {
				return nil, fmt.Errorf("modbus: register %d mit %s reicht über 65535 hinaus", int(reg), typ)
			}

			unit, function := 1.0, byte(3)
			var opts any
			if len(args) > 3 {
				opts = args[3]
			} else if len(args) > 2 {
				if _, isMap := args[2].(map[string]any); isMap {
					opts = args[2]
				}
			}
			if opts != nil {
				m, ok := opts.(map[string]any)
				if !ok {
					return nil, fmt.Errorf("modbus: options muss eine Map sein, z.B. {\"unit\": 3}, ist %T", opts)
				}
				for k, v := range m {
					switch k {
					case "unit":
						f, ok := toFloat(v)
						if !ok || f < 0 || f > 255 || f != math.Trunc(f) {
							return nil, fmt.Errorf("modbus: unit muss eine ganze Zahl von 0 bis 255 sein")
						}
						unit = f
					case "input":
						b, ok := v.(bool)
						if !ok {
							return nil, fmt.Errorf("modbus: input muss true oder false sein")
						}
						if b {
							function = 4
						}
					default:
						return nil, fmt.Errorf("modbus: unbekannte Option %q, erlaubt: unit, input", k)
					}
				}
			}

			addr := modbusAddress(address)
			key := fmt.Sprintf("modbus\n%s\n%d\n%d\n%d\n%d", addr, int(unit), function, int(reg), count)
			entry, seen := rc.httpCache[key]
			if !seen {
				words, err := modbusRead(rc.ctx, addr, byte(unit), function, uint16(reg), uint16(count))
				if err != nil {
					rc.logs = append(rc.logs, fmt.Sprintf("modbus %s Register %d: %v", addr, int(reg), err))
					words = nil // A failure is kept too, so the device is not tried again in this run
				}
				if rc.httpCache == nil {
					rc.httpCache = map[string]any{}
				}
				rc.httpCache[key] = words
				entry = words
			}
			words, _ := entry.([]uint16)
			if len(words) != count {
				return nil, nil
			}
			v := modbusDecode(words, base, lowFirst)
			if v == nil {
				rc.logs = append(rc.logs, fmt.Sprintf("modbus %s Register %d: Gerät meldet keinen Wert", addr, int(reg)))
			}
			return v, nil
		}}
}
