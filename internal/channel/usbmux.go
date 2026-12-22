package channel

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/xml"
	"errors"
	"io"
	"net"
	"strconv"
	"strings"
	"time"
)

const maxUSBMuxMessage = 1 << 20

type plistValue struct {
	XMLName xml.Name
	Text    string `xml:",chardata"`
}
type muxPlist struct {
	XMLName xml.Name `xml:"plist"`
	Dict    struct {
		Values []plistValue `xml:",any"`
	} `xml:"dict"`
}

// Only top-level plist dictionary keys are interpreted. Duplicates and malformed
// types fail closed, preventing two parsers from selecting different operations.
func muxOperation(data []byte) (op, id string, err error) {
	var p muxPlist
	dec := xml.NewDecoder(bytes.NewReader(data))
	if err = dec.Decode(&p); err != nil {
		return
	}
	for {
		token, e := dec.Token()
		if e == io.EOF {
			break
		}
		if e != nil {
			return "", "", e
		}
		if t, ok := token.(xml.CharData); !ok || strings.TrimSpace(string(t)) != "" {
			return "", "", errors.New("多余的 plist 数据")
		}
	}
	err = nil
	values := p.Dict.Values
	if len(values)%2 != 0 {
		return "", "", errors.New("usbmux plist 字典无效")
	}
	seen := map[string]bool{}
	for i := 0; i < len(values); i += 2 {
		k, v := values[i], values[i+1]
		if k.XMLName.Local != "key" || seen[k.Text] {
			return "", "", errors.New("usbmux plist 字典键无效或重复")
		}
		seen[k.Text] = true
		if k.Text == "MessageType" || k.Text == "PairRecordID" {
			if v.XMLName.Local != "string" {
				return "", "", errors.New("usbmux 操作与配对 ID 必须是字符串")
			}
			if k.Text == "MessageType" {
				op = v.Text
			} else {
				id = v.Text
			}
		}
	}
	switch op {
	case "ListDevices", "Listen", "Connect", "ReadBUID":
		return
	case "ReadPairRecord":
		if id == "" || len(id) > 256 {
			return "", "", errors.New("配对记录 ID 无效")
		}
		return
	default:
		return "", "", errors.New("usbmux 操作未允许：" + op)
	}
}
func readMux(r io.Reader) ([]byte, error) {
	var header [16]byte
	if _, err := io.ReadFull(r, header[:]); err != nil {
		return nil, err
	}
	size := binary.LittleEndian.Uint32(header[:4])
	if size < 16 || size > maxUSBMuxMessage || binary.LittleEndian.Uint32(header[4:8]) != 1 || binary.LittleEndian.Uint32(header[8:12]) != 8 {
		return nil, errors.New("仅允许有界的 usbmux plist v1 请求")
	}
	frame := make([]byte, size)
	copy(frame[:16], header[:])
	if _, err := io.ReadFull(r, frame[16:]); err != nil {
		return nil, err
	}
	return frame, nil
}
func muxDenied(header [16]byte) []byte {
	p := []byte(`<?xml version="1.0"?><plist version="1.0"><dict><key>MessageType</key><string>Result</string><key>Number</key><integer>1</integer></dict></plist>`)
	binary.LittleEndian.PutUint32(header[:4], uint32(16+len(p)))
	return append(header[:], p...)
}

// A Connect becomes a raw device stream only after its successful reply.
// A failed Connect closes the connection; it never exposes an unfiltered
// usbmux control socket. Listen is server-to-client only.
func proxyUSBMux(parent context.Context, client net.Conn, open func(context.Context) (io.ReadWriteCloser, error), authorize func(context.Context, string) error) {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	stopClient := context.AfterFunc(ctx, func() { client.Close() })
	defer stopClient()
	defer client.Close()
	br := bufio.NewReader(client)
	// Do not open the device service before a complete client request exists.
	frame, err := readMux(br)
	if err != nil {
		return
	}
	up, err := open(ctx)
	if err != nil {
		return
	}
	defer up.Close()
	stop := context.AfterFunc(ctx, func() { up.Close() })
	defer stop()
	server := bufio.NewReader(up)
	for {
		op, id, err := muxOperation(frame[16:])
		if err == nil && op == "ReadPairRecord" {
			if authorize == nil {
				err = errors.New("配对记录读取默认拒绝")
			} else {
				err = authorize(ctx, id)
			}
		}
		if err != nil {
			client.Write(muxDenied([16]byte(frame[:16])))
			return
		}
		if _, err = up.Write(frame); err != nil {
			return
		}
		timeout := time.AfterFunc(requestWait, func() { up.Close() })
		response, err := readMux(server)
		timeout.Stop()
		if err != nil {
			return
		}
		if binary.LittleEndian.Uint32(response[12:16]) != binary.LittleEndian.Uint32(frame[12:16]) {
			return
		}
		if _, err = client.Write(response); err != nil {
			return
		}
		if op == "Connect" {
			if !muxSuccess(response[16:]) {
				return
			}
			done := make(chan struct{}, 2)
			half := func(dst io.WriteCloser, src io.Reader) {
				if _, err := copyPooled(dst, src); err != nil {
					cancel()
					client.Close()
					up.Close()
				} else if cw, ok := dst.(interface{ CloseWrite() error }); ok {
					if cw.CloseWrite() != nil {
						dst.Close()
					}
				} else {
					dst.Close()
				}
				done <- struct{}{}
			}
			go half(client, server)
			go half(up, br)
			<-done
			<-done
			return
		}
		if op == "Listen" {
			if !muxSuccess(response[16:]) {
				return
			}
			done := make(chan struct{})
			go func() { copyPooled(client, server); client.Close(); close(done) }()
			// Any further input ends the subscription; it cannot become an
			// unfiltered smart socket through Listen either.
			var extra [1]byte
			br.Read(extra[:])
			up.Close()
			client.Close()
			<-done
			return
		}
		frame, err = readMux(br)
		if err != nil {
			return
		}
	}
}

func muxSuccess(payload []byte) bool {
	var p muxPlist
	if xml.Unmarshal(payload, &p) != nil {
		return false
	}
	values := p.Dict.Values
	if len(values)%2 != 0 {
		return false
	}
	found := false
	for i := 0; i < len(values); i += 2 {
		if values[i].XMLName.Local != "key" {
			return false
		}
		if values[i].Text == "Number" {
			if found || values[i+1].XMLName.Local != "integer" {
				return false
			}
			n, e := strconv.ParseInt(strings.TrimSpace(values[i+1].Text), 10, 64)
			if e != nil || n != 0 {
				return false
			}
			found = true
		}
	}
	return found
}
