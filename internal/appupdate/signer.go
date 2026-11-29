package appupdate

import (
	"bytes"
	"crypto/sha256"
	"crypto/x509"
	"debug/macho"
	"encoding/asn1"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
)

// BG97-02: who signed a package. The Mac installs only a package whose
// signature satisfies its own designated requirement, so two Macs signed by
// different certificates cannot update each other. loomd reads the signer
// from the main executable's code signature — the certificate the CMS
// SignerInfo names — and keeps its SHA-256 in the manifest. Nothing here
// verifies the signature; the Mac does that before installing.

const (
	lcCodeSignature   = 0x1d
	csSuperBlob       = 0xfade0cc0
	csBlobWrapper     = 0xfade0b01
	csSlotSignature   = 0x10000
	maxSignatureBytes = 4 << 20
)

var errSignature = errors.New("主程序的代码签名无法解析")

// signerOf is the hex SHA-256 of the signing certificate, "" for an ad-hoc
// signed or unsigned executable.
func signerOf(exe []byte) (string, error) {
	cert, err := signerCertificate(exe)
	if err != nil || cert == nil {
		return "", err
	}
	sum := sha256.Sum256(cert.Raw)
	return hex.EncodeToString(sum[:]), nil
}

// signerCertificate is nil without a CMS signature (unsigned or ad-hoc).
func signerCertificate(exe []byte) (*x509.Certificate, error) {
	f, base, err := thinMachO(exe)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	for _, l := range f.Loads {
		raw := l.Raw()
		if len(raw) < 16 || f.ByteOrder.Uint32(raw) != lcCodeSignature {
			continue
		}
		off, size := uint64(f.ByteOrder.Uint32(raw[8:])), uint64(f.ByteOrder.Uint32(raw[12:]))
		if size > maxSignatureBytes || base+off+size > uint64(len(exe)) {
			return nil, errSignature
		}
		cms, err := cmsSlot(exe[base+off : base+off+size])
		if err != nil || len(cms) == 0 {
			return nil, err
		}
		return cmsSigner(cms)
	}
	return nil, nil
}

func thinMachO(exe []byte) (*macho.File, uint64, error) {
	if fat, err := macho.NewFatFile(bytes.NewReader(exe)); err == nil {
		if len(fat.Arches) != 1 {
			fat.Close()
			return nil, 0, fmt.Errorf("包含 %d 个架构，需要单架构包", len(fat.Arches))
		}
		return fat.Arches[0].File, uint64(fat.Arches[0].Offset), nil
	}
	f, err := macho.NewFile(bytes.NewReader(exe))
	return f, 0, err
}

// cmsSlot returns the CMS bytes of the SuperBlob's signature slot; empty for
// an ad-hoc signature (no slot, or an empty wrapper).
func cmsSlot(b []byte) ([]byte, error) {
	be := binary.BigEndian
	if len(b) < 12 || be.Uint32(b) != csSuperBlob {
		return nil, errSignature
	}
	count := be.Uint32(b[8:])
	if uint64(count)*8+12 > uint64(len(b)) {
		return nil, errSignature
	}
	for i := uint32(0); i < count; i++ {
		entry := b[12+8*i:]
		if be.Uint32(entry) != csSlotSignature {
			continue
		}
		off := uint64(be.Uint32(entry[4:]))
		if off+8 > uint64(len(b)) || be.Uint32(b[off:]) != csBlobWrapper {
			return nil, errSignature
		}
		length := uint64(be.Uint32(b[off+4:]))
		if length < 8 || off+length > uint64(len(b)) {
			return nil, errSignature
		}
		return b[off+8 : off+length], nil
	}
	return nil, nil
}

// cmsSigner finds the certificate the first SignerInfo names: by issuer and
// serial number (version 1) or by subject key identifier (version 3).
// Apple's /usr/bin/codesign encodes the CMS container with BER indefinite
// lengths (0x30 0x80 … 0x00 0x00), which encoding/asn1 rejects until
// normalized to definite-length DER.
func cmsSigner(der []byte) (*x509.Certificate, error) {
	normalized, _, _, err := berElementToDER(der, 0)
	if err != nil {
		return nil, errSignature
	}
	der = normalized
	var ci struct {
		Type    asn1.ObjectIdentifier
		Content asn1.RawValue `asn1:"tag:0"` // [0] EXPLICIT SignedData
	}
	var signedData asn1.RawValue
	if _, err := asn1.Unmarshal(der, &ci); err != nil {
		return nil, errSignature
	}
	if _, err := asn1.Unmarshal(ci.Content.Bytes, &signedData); err != nil || signedData.Tag != asn1.TagSequence {
		return nil, errSignature
	}
	elems, err := sequence(signedData.Bytes)
	if err != nil || len(elems) < 2 {
		return nil, errSignature
	}
	var certs []*x509.Certificate
	var signerInfos []byte
	for _, e := range elems[1:] { // skip version
		switch {
		case e.Class == asn1.ClassContextSpecific && e.Tag == 0:
			raw, err := sequence(e.Bytes)
			if err != nil {
				return nil, errSignature
			}
			for _, r := range raw {
				if c, err := x509.ParseCertificate(r.FullBytes); err == nil {
					certs = append(certs, c)
				}
			}
		case e.Class == asn1.ClassUniversal && e.Tag == asn1.TagSet:
			signerInfos = e.Bytes // the last SET is signerInfos; digestAlgorithms comes first
		}
	}
	infos, err := sequence(signerInfos)
	if err != nil || len(infos) == 0 {
		return nil, errSignature
	}
	fields, err := sequence(infos[0].Bytes)
	if err != nil || len(fields) < 2 {
		return nil, errSignature
	}
	sid := fields[1]
	for _, c := range certs {
		if sid.Class == asn1.ClassContextSpecific && sid.Tag == 0 {
			if bytes.Equal(sid.Bytes, c.SubjectKeyId) {
				return c, nil
			}
			continue
		}
		var is struct {
			Issuer asn1.RawValue
			Serial *big.Int
		}
		if _, err := asn1.Unmarshal(sid.FullBytes, &is); err == nil &&
			bytes.Equal(is.Issuer.FullBytes, c.RawIssuer) && is.Serial.Cmp(c.SerialNumber) == 0 {
			return c, nil
		}
	}
	return nil, fmt.Errorf("%w：签名者的证书不在签名里", errSignature)
}

// sequence splits the contents of a constructed value into its elements.
func sequence(b []byte) ([]asn1.RawValue, error) {
	var out []asn1.RawValue
	for len(b) > 0 {
		var v asn1.RawValue
		rest, err := asn1.Unmarshal(b, &v)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
		b = rest
	}
	return out, nil
}

const maxASN1Depth = 32

// berElementToDER converts one BER TLV at the start of b into definite-length
// DER, preserving definite-length subtrees (such as X.509 certificates) byte
// for byte whenever nothing inside them uses indefinite length.
func berElementToDER(b []byte, depth int) (out, rest []byte, changed bool, err error) {
	if depth > maxASN1Depth || len(b) < 2 {
		return nil, nil, false, errSignature
	}
	first := b[0]
	pos := 1
	if first&0x1f == 0x1f {
		for {
			if pos >= len(b) || pos > 6 {
				return nil, nil, false, errSignature
			}
			c := b[pos]
			pos++
			if c&0x80 == 0 {
				break
			}
		}
	}
	if pos >= len(b) {
		return nil, nil, false, errSignature
	}
	tagBytes := b[:pos]
	constructed := first&0x20 != 0
	lb := b[pos]
	pos++

	if lb == 0x80 {
		if !constructed {
			return nil, nil, false, errSignature
		}
		cur := b[pos:]
		// Universal constructed OCTET STRING (0x24) coalesces primitive chunks into 0x04.
		if first == 0x24 {
			var payload []byte
			for {
				if len(cur) < 2 {
					return nil, nil, false, errSignature
				}
				if cur[0] == 0x00 && cur[1] == 0x00 {
					cur = cur[2:]
					break
				}
				child, next, _, err := berElementToDER(cur, depth+1)
				if err != nil {
					return nil, nil, false, err
				}
				var rv asn1.RawValue
				if _, err := asn1.Unmarshal(child, &rv); err != nil || rv.Class != asn1.ClassUniversal || rv.Tag != asn1.TagOctetString {
					return nil, nil, false, errSignature
				}
				payload = append(payload, rv.Bytes...)
				cur = next
			}
			return encodeTLV([]byte{0x04}, payload), cur, true, nil
		}
		var children []byte
		for {
			if len(cur) < 2 {
				return nil, nil, false, errSignature
			}
			if cur[0] == 0x00 && cur[1] == 0x00 {
				cur = cur[2:]
				break
			}
			child, next, _, err := berElementToDER(cur, depth+1)
			if err != nil {
				return nil, nil, false, err
			}
			children = append(children, child...)
			cur = next
		}
		return encodeTLV(tagBytes, children), cur, true, nil
	}

	var length int
	if lb < 0x80 {
		length = int(lb)
	} else {
		n := int(lb & 0x7f)
		if n == 0 || n > 4 || pos+n > len(b) {
			return nil, nil, false, errSignature
		}
		for i := 0; i < n; i++ {
			length = (length << 8) | int(b[pos+i])
		}
		pos += n
	}
	if length < 0 || pos+length > len(b) {
		return nil, nil, false, errSignature
	}
	rawTLV := b[:pos+length]
	rest = b[pos+length:]
	if !constructed {
		return rawTLV, rest, false, nil
	}
	cur := b[pos : pos+length]
	var children []byte
	anyChanged := false
	for len(cur) > 0 {
		child, next, ch, err := berElementToDER(cur, depth+1)
		if err != nil {
			// Implicitly tagged non-TLV payload with constructed bit: keep raw bytes.
			return rawTLV, rest, false, nil
		}
		if ch {
			anyChanged = true
		}
		children = append(children, child...)
		cur = next
	}
	if !anyChanged {
		return rawTLV, rest, false, nil
	}
	return encodeTLV(tagBytes, children), rest, true, nil
}

func encodeTLV(tag, body []byte) []byte {
	n := len(body)
	var lenBytes []byte
	switch {
	case n < 0x80:
		lenBytes = []byte{byte(n)}
	case n <= 0xff:
		lenBytes = []byte{0x81, byte(n)}
	case n <= 0xffff:
		lenBytes = []byte{0x82, byte(n >> 8), byte(n)}
	case n <= 0xffffff:
		lenBytes = []byte{0x83, byte(n >> 16), byte(n >> 8), byte(n)}
	default:
		lenBytes = []byte{0x84, byte(n >> 24), byte(n >> 16), byte(n >> 8), byte(n)}
	}
	out := make([]byte, 0, len(tag)+len(lenBytes)+n)
	out = append(out, tag...)
	out = append(out, lenBytes...)
	out = append(out, body...)
	return out
}

// SignerLabel is the short form messages show.
func SignerLabel(s string) string { return signerLabel(s) }

func signerLabel(s string) string {
	if s == "" {
		return "临时签名（ad-hoc）"
	}
	return "证书 " + s[:12]
}
