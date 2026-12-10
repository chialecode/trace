package sign

import (
	"crypto/md5"
	"encoding/binary"
	"encoding/hex"
	"math/bits"
)

const (
	// HeaderXGorgon is the HTTP header carrying the 0404 App request signature.
	HeaderXGorgon = "X-Gorgon"
	// HeaderXKhronos is the HTTP header carrying the Unix-second signature timestamp.
	HeaderXKhronos = "X-Khronos"
	// HeaderXSSStub is the HTTP header carrying the uppercase hex MD5 of a POST body.
	HeaderXSSStub = "X-SS-STUB"

	xgorgonPayloadLen  = 20
	xgorgonResetMarker = 0x55
)

var (
	xgorgonKey = [8]byte{0x1E, 0x00, 0xE0, 0xE4, 0x93, 0x45, 0x01, 0xD0}
	// xgorgonPrefix encodes version 0404, key bytes [7] and [3], and fixed trailer 0001.
	xgorgonPrefix = "0404" + hex.EncodeToString([]byte{xgorgonKey[7], xgorgonKey[3]}) + "0001"
	xgorgonTable  = buildXGorgonTable()
)

func buildXGorgonTable() [256]byte {
	var table [256]byte
	for i := range table {
		table[i] = byte(i)
	}
	carry := 0
	for i := 0; i < len(table); i++ {
		var value int
		switch {
		case i == 0:
			value = 0
		case carry != 0:
			value = carry
		default:
			value = int(table[i-1])
		}
		if value == xgorgonResetMarker && i != 1 && carry != xgorgonResetMarker {
			value = 0
		}
		idx := (value + i + int(xgorgonKey[i%len(xgorgonKey)])) & 0xFF
		if idx < i {
			carry = idx
		} else {
			carry = 0
		}
		table[i] = table[idx]
	}
	return table
}

// XGorgon computes the Douyin App X-Gorgon (0404) signature header using only the
// Go standard library. rawQuery must be the exact wire-encoded query string sent
// on the HTTP request (hashed even when empty). body and cookie contribute their
// first 4 MD5 bytes only when non-empty and zero bytes otherwise. khronos must
// match the Unix-second value placed in the X-Khronos header.
func XGorgon(rawQuery, body, cookie string, khronos int64) string {
	var payload [xgorgonPayloadLen]byte

	qSum := md5.Sum([]byte(rawQuery))
	copy(payload[0:4], qSum[:4])

	if body != "" {
		bSum := md5.Sum([]byte(body))
		copy(payload[4:8], bSum[:4])
	}
	if cookie != "" {
		cSum := md5.Sum([]byte(cookie))
		copy(payload[8:12], cSum[:4])
	}
	// Bytes 12..15 remain zero.
	binary.BigEndian.PutUint32(payload[16:20], uint32(khronos))

	work := xgorgonTable
	var scrambled [xgorgonPayloadLen]byte
	prev := 0
	for i := 0; i < xgorgonPayloadLen; i++ {
		prev = (int(xgorgonTable[i+1]) + prev) & 0xFF
		picked := work[prev]
		work[i+1] = picked
		scrambled[i] = payload[i] ^ work[(int(picked)+int(picked))&0xFF]
	}

	out := scrambled
	for i := 0; i < xgorgonPayloadLen; i++ {
		swapped := ((out[i] & 0x0F) << 4) | (out[i] >> 4)
		next := out[(i+1)%xgorgonPayloadLen]
		mixed := bits.Reverse8(swapped^next) ^ byte(xgorgonPayloadLen)
		out[i] = ^mixed
	}

	return xgorgonPrefix + hex.EncodeToString(out[:])
}

// XSSStub returns the uppercase 32-char hexadecimal MD5 digest of body for the
// X-SS-STUB header, or "" when body is empty.
func XSSStub(body string) string {
	if body == "" {
		return ""
	}
	sum := md5.Sum([]byte(body))
	var dst [32]byte
	hex.Encode(dst[:], sum[:])
	for i, c := range dst {
		if c >= 'a' && c <= 'f' {
			dst[i] = c - ('a' - 'A')
		}
	}
	return string(dst[:])
}
