package providers

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"strconv"
)

func newMeterFile(engine, path string, offset int64) jsonlFile {
	f := jsonlFile{path: path, offset: offset}
	switch engine {
	case "claude":
		f.meterImage = acceptMeterImage
	case "codex":
		f.checkAppend = true
		// When payload precedes type the prefix cannot rule out accounting.
		// Only a confirmed, irrelevant message can cross the generic cap.
		f.meterImage = func(line []byte, _ int64) bool {
			var r codexRecordKinds
			return json.Unmarshal(line, &r) == nil && r.Type == "response_item" && r.Payload.Type == "message"
		}
	}
	return f
}

func acceptMeterImage(line []byte, _ int64) bool {
	var record object
	return bytes.Contains(line, claudeImageNeedle) && json.Unmarshal(line, &record) == nil && claudeLargeRecord(record)
}

// Only metering readers can discard inline image bytes. Keep the raster
// header and remove whole base64 quartets so padding, JSON syntax and the
// surrounding message (including error text) still reach the usual decoders.
type meterImageData struct {
	start   int  // first byte inside an image string, or zero outside one
	keep    int  // encoded header size
	digits  int  // original base64 digits, excluding padding
	encoded int  // original string length, including padding and CR/LF
	escape  int  // beginning of an unfinished JSON escape in the buffer
	discard bool // Codex URL or a Claude image that exceeded its own budget
}

// A string value can start at a chunk boundary (after a colon in the
// preceding chunk) or after a colon in this chunk. Copy other text in bulk,
// including the escaped quotes common in command output.
func nextStringValue(part []byte) int {
	for i := 0; i < len(part); {
		i = skipSpace(part, i)
		if i < len(part) && part[i] == '"' {
			return i
		}
		colon := bytes.IndexByte(part[i:], ':')
		if colon < 0 {
			break
		}
		i += colon + 1
	}
	return len(part)
}

func (m *meterImageData) write(dst *bytes.Buffer, part []byte) bool {
	for len(part) > 0 {
		if m.start == 0 {
			i := nextStringValue(part)
			if dst.Len()+min(i+1, len(part)) > maxRecord {
				return false
			}
			dst.Write(part[:i])
			if i == len(part) {
				break
			}
			// Look behind so the key and colon can straddle a read boundary.
			prev, colon := bytes.CutSuffix(bytes.TrimRight(dst.Bytes(), " \t\r"), []byte(":"))
			if colon {
				key := bytes.TrimRight(prev, " \t\r")
				switch {
				case bytes.HasSuffix(key, []byte(`"data"`)):
					m.start = dst.Len() + 1
					m.keep = base64.StdEncoding.EncodedLen(rasterHeaderBytes)
				case bytes.HasSuffix(key, []byte(`"image_url"`)):
					m.start, m.discard = dst.Len()+1, true
				}
			}
			dst.WriteByte('"')
			part = part[i+1:]
			continue
		}
		// Preserve JSON syntax checks while discarding ordinary bytes.
		if m.discard && m.escape == 0 {
			for len(part) > 0 && part[0] >= ' ' && part[0] != '"' && part[0] != '\\' {
				part = part[1:]
			}
			if len(part) == 0 {
				break
			}
		}
		if m.escape != 0 || part[0] == '\\' || part[0] == '=' {
			m.writeEscape(dst, part[0])
			part = part[1:]
		} else {
			n := 0
			for n < len(part) && stdBase64Alpha[part[n]] {
				n++
			}
			if n == 0 {
				// Leave the closing quote or invalid input intact.
				*m = meterImageData{}
				continue
			}
			m.writeDigits(dst, part[:n])
			part = part[n:]
		}
		if dst.Len() > maxRecord {
			return false
		}
		// One bad block need not invalidate a second, valid image in the
		// same message. Leave this data string empty for claudeLargeRecord.
		if m.digits > base64.RawStdEncoding.EncodedLen(maxRetainedImageBytes) || m.encoded > maxImageBase64Len {
			m.discardValue(dst)
		}
	}
	return dst.Len() <= maxRecord
}

func (m *meterImageData) discardValue(dst *bytes.Buffer) {
	dst.Truncate(m.start)
	*m = meterImageData{start: m.start, discard: true}
}

func (m *meterImageData) writeDigits(dst *bytes.Buffer, digits []byte) {
	if dst.Bytes()[dst.Len()-1] == '=' { // data after padding
		m.discardValue(dst)
		return
	}
	m.digits += len(digits)
	m.encoded += len(digits)
	// Match inspectRasterBase64's short and extended header reads.
	for dst.Len()-m.start < m.keep && len(digits) > 0 {
		n := min(m.keep-(dst.Len()-m.start), len(digits))
		dst.Write(digits[:n])
		digits = digits[n:]
		if dst.Len()-m.start == m.keep && m.keep == base64.StdEncoding.EncodedLen(rasterHeaderBytes) {
			if _, ok := validateRasterBase64(string(dst.Bytes()[m.start:])); !ok {
				m.keep = base64.StdEncoding.EncodedLen(rasterExtendedHeaderBytes)
			}
		}
	}
	dst.Write(digits[:len(digits)%4])
	if dst.Len()-m.start >= m.keep+4 {
		dst.Truncate(dst.Len() - 4)
	}
}

// Count padding and JSON escapes through the end of the string. An escaped
// CR/LF after '=' still counts against the native encoded length limit.
func (m *meterImageData) writeEscape(dst *bytes.Buffer, c byte) {
	if m.escape == 0 {
		if c == '=' {
			m.encoded++
		} else {
			m.escape = dst.Len()
		}
		dst.WriteByte(c)
		return
	}
	dst.WriteByte(c)
	raw := dst.Bytes()[m.escape:]
	if raw[1] == 'u' && len(raw) < 6 {
		return
	}
	value := rune('/')
	if raw[1] != '/' {
		var err error
		value, _, _, err = strconv.UnquoteChar(string(raw), '"')
		if err != nil || raw[1] != 'u' && raw[1] != 'n' && raw[1] != 'r' {
			*m = meterImageData{}
			return
		}
	}
	if value > 127 || !stdBase64Alpha[value] && value != '\r' && value != '\n' && value != '=' {
		*m = meterImageData{}
		return
	}
	dst.Truncate(m.escape)
	m.escape = 0
	if m.discard {
		return
	}
	if stdBase64Alpha[value] {
		m.writeDigits(dst, []byte{byte(value)})
	} else {
		m.encoded++
		if value == '=' {
			dst.WriteByte('=')
		}
	}
}
