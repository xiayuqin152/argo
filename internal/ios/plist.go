// Package ios implements Apple's usbmux, paired lockdownd sessions and
// screenshotr's DeviceLink protocol over Argo's authenticated USB channel.
package ios

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"

	"howett.net/plist"
)

const (
	muxHeaderSize     = 16
	muxVersion        = 1
	muxMessagePlist   = 8
	MaxUsbmuxMessage  = 1 << 20
	maxServiceMessage = 32 << 20
)

type PlistDict = map[string]any

func marshalPlist(value PlistDict) ([]byte, error) { return plist.Marshal(value, plist.XMLFormat) }
func parsePlist(raw []byte) (map[string]any, error) {
	var value map[string]any
	_, err := plist.Unmarshal(raw, &value)
	if err == nil && value == nil {
		err = fmt.Errorf("plist 顶层不是字典")
	}
	return value, err
}
func frameUsbmux(payload []byte, tag uint32) []byte {
	frame := make([]byte, 16+len(payload))
	binary.LittleEndian.PutUint32(frame, uint32(len(frame)))
	binary.LittleEndian.PutUint32(frame[4:], 1)
	binary.LittleEndian.PutUint32(frame[8:], 8)
	binary.LittleEndian.PutUint32(frame[12:], tag)
	copy(frame[16:], payload)
	return frame
}
func readMuxMessage(r io.Reader) (uint32, []byte, error) {
	var head [16]byte
	if _, err := io.ReadFull(r, head[:]); err != nil {
		return 0, nil, err
	}
	size := binary.LittleEndian.Uint32(head[:4])
	if size < 16 || size > MaxUsbmuxMessage || binary.LittleEndian.Uint32(head[4:]) != 1 || binary.LittleEndian.Uint32(head[8:]) != 8 {
		return 0, nil, fmt.Errorf("usbmux 帧无效")
	}
	body := make([]byte, size-16)
	_, err := io.ReadFull(r, body)
	return binary.LittleEndian.Uint32(head[12:]), body, err
}
func readUsbmuxFrame(r io.Reader) ([]byte, error) {
	_, body, err := readMuxMessage(r)
	return body, err
}
func writeServicePlist(w io.Writer, value any) error {
	return writeServiceFormat(w, value, plist.BinaryFormat)
}

func writeServiceFormat(w io.Writer, value any, format int) error {
	body, err := plist.Marshal(value, format)
	if err != nil {
		return err
	}
	if len(body) > maxServiceMessage {
		return fmt.Errorf("iOS plist 消息超过上限")
	}
	var head [4]byte
	binary.BigEndian.PutUint32(head[:], uint32(len(body)))
	if _, err := io.Copy(w, bytes.NewReader(head[:])); err != nil {
		return err
	}
	_, err = io.Copy(w, bytes.NewReader(body))
	return err
}
func readServicePlist(r io.Reader) (any, error) {
	var head [4]byte
	if _, err := io.ReadFull(r, head[:]); err != nil {
		return nil, err
	}
	size := binary.BigEndian.Uint32(head[:])
	if size == 0 || size > maxServiceMessage {
		return nil, fmt.Errorf("iOS plist 消息长度无效：%d", size)
	}
	body := make([]byte, size)
	if _, err := io.ReadFull(r, body); err != nil {
		return nil, err
	}
	var value any
	_, err := plist.Unmarshal(body, &value)
	return value, err
}
func plistString(value map[string]any, key string) string { s, _ := value[key].(string); return s }
func plistInt(value map[string]any, key string) int64 {
	switch n := value[key].(type) {
	case uint64:
		if n <= 1<<63-1 {
			return int64(n)
		}
	case int64:
		return n
	case int:
		return int64(n)
	}
	return 0
}
