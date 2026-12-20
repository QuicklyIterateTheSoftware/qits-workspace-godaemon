package acp

import (
	"crypto/md5"
	"encoding/hex"
)

// KimiChatUUIDForKey mints the deterministic UUID shared by both the live ACP
// normalizer and the wire.jsonl transcript importer so the same logical event
// receives the same uuid on both sides of the ChatSession.Attach seam.
//
// Matches Java's UUID.nameUUIDFromBytes(("qits-kimi:" + key).getBytes(UTF_8))
// byte-for-byte (MD5 with RFC 4122 version 3 and variant bits set).
func KimiChatUUIDForKey(key string) string {
	sum := md5.Sum([]byte("qits-kimi:" + key))
	sum[6] = (sum[6] & 0x0f) | 0x30 // version 3
	sum[8] = (sum[8] & 0x3f) | 0x80 // RFC 4122 variant
	var buf [36]byte
	hex.Encode(buf[0:8], sum[0:4])
	buf[8] = '-'
	hex.Encode(buf[9:13], sum[4:6])
	buf[13] = '-'
	hex.Encode(buf[14:18], sum[6:8])
	buf[18] = '-'
	hex.Encode(buf[19:23], sum[8:10])
	buf[23] = '-'
	hex.Encode(buf[24:36], sum[10:16])
	return string(buf[:])
}

// KimiChatUUIDForToolCall returns the tool-call event's deterministic uuid.
func KimiChatUUIDForToolCall(toolCallID string) string {
	return KimiChatUUIDForKey("tool:" + toolCallID)
}

// KimiChatUUIDForToolResult returns the tool-result event's deterministic uuid.
func KimiChatUUIDForToolResult(toolCallID string) string {
	return KimiChatUUIDForKey("toolresult:" + toolCallID)
}

// KimiChatUUIDForMessage returns a message event's deterministic uuid keyed by
// session (or session/sidechain), kind ("a"/"t"/"u"), and index.
func KimiChatUUIDForMessage(sessionID, kind string, index int) string {
	return KimiChatUUIDForKey(sessionID + ":" + kind + ":" + itoa(index))
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}
