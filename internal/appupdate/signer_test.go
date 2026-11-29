package appupdate

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/binary"
	"encoding/hex"
	"math/big"
	"os"
	"strings"
	"testing"
	"time"
)

// testCert is a self-signed certificate like mac/build.sh's "Loom Local
// Signing" identity.
func testCert(t *testing.T, name string) *x509.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: name},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, _ := x509.ParseCertificate(der)
	return cert
}

// cms is the shape codesign writes into the signature slot: ContentInfo with
// SignedData carrying the certificates and one SignerInfo naming the leaf by
// issuer and serial. Signatures are not checked by loomd, so they are empty.
func cms(t *testing.T, leaf *x509.Certificate, extra ...*x509.Certificate) []byte {
	t.Helper()
	type issuerSerial struct {
		Issuer asn1.RawValue
		Serial *big.Int
	}
	type algorithm struct{ OID asn1.ObjectIdentifier }
	type signerInfo struct {
		Version   int
		Sid       issuerSerial
		Digest    algorithm
		Signature algorithm
		Value     []byte
	}
	var certs []byte
	for _, c := range append(extra, leaf) { // leaf last: order must not matter
		certs = append(certs, c.Raw...)
	}
	si, err := asn1.Marshal(signerInfo{1, issuerSerial{asn1.RawValue{FullBytes: leaf.RawIssuer}, leaf.SerialNumber},
		algorithm{asn1.ObjectIdentifier{2, 16, 840, 1, 101, 3, 4, 2, 1}}, algorithm{asn1.ObjectIdentifier{1, 2, 840, 10045, 4, 3, 2}}, []byte{}})
	if err != nil {
		t.Fatal(err)
	}
	signed, err := asn1.Marshal(struct {
		Version      int
		Digests      asn1.RawValue
		Encap        struct{ OID asn1.ObjectIdentifier }
		Certificates asn1.RawValue
		SignerInfos  asn1.RawValue
	}{1, asn1.RawValue{Tag: 17, IsCompound: true, Class: 0}, struct{ OID asn1.ObjectIdentifier }{asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 7, 1}},
		asn1.RawValue{Class: 2, Tag: 0, IsCompound: true, Bytes: certs}, asn1.RawValue{Tag: 17, IsCompound: true, Bytes: si}})
	if err != nil {
		t.Fatal(err)
	}
	out, err := asn1.Marshal(struct {
		Type    asn1.ObjectIdentifier
		Content asn1.RawValue // [0] EXPLICIT SignedData
	}{asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 7, 2}, asn1.RawValue{Class: 2, Tag: 0, IsCompound: true, Bytes: signed}})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// signedMachO is a thin arm64 executable whose LC_CODE_SIGNATURE points at a
// SuperBlob with a CodeDirectory placeholder and the CMS wrapper slot.
// cmsBlob nil: ad-hoc (an empty wrapper, as codesign -s - writes).
func signedMachO(cmsBlob []byte) []byte {
	be := binary.BigEndian
	blob := func(magic uint32, body []byte) []byte {
		b := make([]byte, 8, 8+len(body))
		be.PutUint32(b, magic)
		be.PutUint32(b[4:], uint32(8+len(body)))
		return append(b, body...)
	}
	slots := [][2]any{{uint32(0), blob(0xfade0c02, make([]byte, 16))}, {uint32(0x10000), blob(0xfade0b01, cmsBlob)}}
	head := make([]byte, 12+8*len(slots))
	be.PutUint32(head, 0xfade0cc0)
	be.PutUint32(head[8:], uint32(len(slots)))
	var body []byte
	for i, s := range slots {
		be.PutUint32(head[12+8*i:], s[0].(uint32))
		be.PutUint32(head[16+8*i:], uint32(len(head)+len(body)))
		body = append(body, s[1].([]byte)...)
	}
	super := append(head, body...)
	be.PutUint32(super[4:], uint32(len(super)))

	le := binary.LittleEndian
	hdr := make([]byte, 32+16)
	le.PutUint32(hdr[0:], 0xfeedfacf)
	le.PutUint32(hdr[4:], 0x0100000c) // CPU_TYPE_ARM64
	le.PutUint32(hdr[12:], 2)         // MH_EXECUTE
	le.PutUint32(hdr[16:], 1)         // ncmds
	le.PutUint32(hdr[20:], 16)        // sizeofcmds
	le.PutUint32(hdr[32:], 0x1d)      // LC_CODE_SIGNATURE
	le.PutUint32(hdr[36:], 16)
	le.PutUint32(hdr[40:], uint32(len(hdr)))
	le.PutUint32(hdr[44:], uint32(len(super)))
	return append(hdr, super...)
}

func digest(c *x509.Certificate) string { s := sha256.Sum256(c.Raw); return hex.EncodeToString(s[:]) }

// berIndefiniteCMS wraps SignedData with BER indefinite-length containers
// (0x30 0x80 … 0x00 0x00 and 0xa0 0x80 … 0x00 0x00), matching /usr/bin/codesign
// on macOS.
func berIndefiniteCMS(t *testing.T, leaf *x509.Certificate, extra ...*x509.Certificate) []byte {
	t.Helper()
	der := cms(t, leaf, extra...)
	var ci struct {
		Type    asn1.ObjectIdentifier
		Content asn1.RawValue `asn1:"tag:0"`
	}
	if _, err := asn1.Unmarshal(der, &ci); err != nil {
		t.Fatal(err)
	}
	var sd asn1.RawValue
	if _, err := asn1.Unmarshal(ci.Content.Bytes, &sd); err != nil {
		t.Fatal(err)
	}
	oidDER, err := asn1.Marshal(ci.Type)
	if err != nil {
		t.Fatal(err)
	}
	wrapIndef := func(tag byte, body []byte) []byte {
		out := make([]byte, 0, len(body)+4)
		out = append(out, tag, 0x80)
		out = append(out, body...)
		return append(out, 0x00, 0x00)
	}
	// ContentInfo (30 80) -> oid + [0] (a0 80) -> SignedData (30 80) + trailing zero pad.
	inner := wrapIndef(0x30, sd.Bytes)
	explicit0 := wrapIndef(0xa0, inner)
	return append(wrapIndef(0x30, append(oidDER, explicit0...)), 0x00, 0x00, 0x00, 0x00)
}

// BG97-02: the signer is the leaf certificate that the SignerInfo names,
// whatever the certificate order; ad-hoc and unsigned have none.
func TestSignerOfAnExecutable(t *testing.T) {
	leaf, other := testCert(t, "Apple Development: Loom Local Signing"), testCert(t, "Some CA")
	for _, c := range []struct {
		name string
		exe  []byte
		want string
		err  string
	}{
		{"local signing", signedMachO(cms(t, leaf)), digest(leaf), ""},
		{"apple codesign BER indefinite length", signedMachO(berIndefiniteCMS(t, leaf, other)), digest(leaf), ""},
		{"leaf after another certificate", signedMachO(cms(t, leaf, other)), digest(leaf), ""},
		{"ad-hoc", signedMachO(nil), "", ""},
		{"unsigned", fakeMachO("arm64"), "", ""},
		{"damaged CMS", signedMachO([]byte{0x30, 0x03, 0x01}), "", "代码签名无法解析"},
	} {
		got, err := signerOf(c.exe)
		if got != c.want || (c.err == "") != (err == nil) || err != nil && !strings.Contains(err.Error(), c.err) {
			t.Errorf("%s: %q %v, want %q %q", c.name, got, err, c.want, c.err)
		}
	}
}

// Real data shape: a package built by mac/build.sh with the local signing
// identity. Its designated requirement pins `certificate root = H"<sha1>"`;
// the self-signed leaf loomd reads must be that root.
//
//	LOOM_TEST_ARGO_ZIP=/path/Argo-macos-arm64.zip LOOM_TEST_ARGO_ROOT_SHA1=ff38a5…
func TestSignerOfARealPackage(t *testing.T) {
	zipPath, root := os.Getenv("LOOM_TEST_ARGO_ZIP"), os.Getenv("LOOM_TEST_ARGO_ROOT_SHA1")
	if zipPath == "" || root == "" {
		t.Skip("set LOOM_TEST_ARGO_ZIP and LOOM_TEST_ARGO_ROOT_SHA1")
	}
	info, err := inspectZip(zipPath)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := signerCertificate(info.exe)
	if err != nil || cert == nil {
		t.Fatalf("no signer: %v", err)
	}
	if s := sha1.Sum(cert.Raw); hex.EncodeToString(s[:]) != root {
		t.Fatalf("leaf sha1 %x is not the designated root %s (%s)", s, root, cert.Subject)
	}
	if info.signer != digest(cert) {
		t.Fatalf("signer %s", info.signer)
	}
}

// signedZip is validEntries with a given main executable.
func signedZip(t *testing.T, build string, exe []byte) string {
	t.Helper()
	entries := validEntries(build, "0.1.0", "", "arm64")
	entries[1].body = exe
	return writeRawZip(t, t.TempDir(), "Argo-macos-arm64.zip", entries)
}

// The CLI is the LD: it replaces a package from another signer whatever its
// build. A Mac's upload never replaces another signer's package, newer or
// not, and says so; same signer keeps the build rule.
func TestPublishSignerRules(t *testing.T) {
	ld, colleague := testCert(t, "LD"), testCert(t, "colleague")
	ldExe, colleagueExe := signedMachO(cms(t, ld)), signedMachO(cms(t, colleague))
	upload := func(t *testing.T, build string, exe []byte) (Manifest, error) {
		b, _ := os.ReadFile(signedZip(t, build, exe))
		return PublishUpload(bytes.NewReader(b), "arm64")
	}
	stateDir(t)
	m, err := Publish(signedZip(t, "120", ldExe), "", "", "", false)
	if err != nil || m.Signer != digest(ld) {
		t.Fatalf("LD publish: %+v %v", m, err)
	}
	if _, err := upload(t, "125", colleagueExe); err == nil || !strings.Contains(err.Error(), "签名不同") ||
		!strings.Contains(err.Error(), digest(ld)[:12]) || !strings.Contains(err.Error(), digest(colleague)[:12]) {
		t.Fatalf("other signer's upload: %v", err)
	}
	if got, _ := Latest("arm64"); got != m {
		t.Fatalf("refused upload replaced the release: %+v", got)
	}
	if got, err := upload(t, "121", ldExe); err != nil || got.Build != "121" {
		t.Fatalf("same signer, newer: %+v %v", got, err)
	}
	if _, err := upload(t, "121", ldExe); err == nil || !strings.Contains(err.Error(), "不大于") {
		t.Fatalf("same signer, same build: %v", err)
	}

	// A colleague's package got there first (no package before it).
	stateDir(t)
	if _, err := upload(t, "125", colleagueExe); err != nil {
		t.Fatal(err)
	}
	if got, err := Publish(signedZip(t, "120", ldExe), "", "", "", false); err != nil || got.Build != "120" || got.Signer != digest(ld) {
		t.Fatalf("LD blocked by another signer's higher build: %+v %v", got, err)
	}
	if _, err := Publish(signedZip(t, "119", ldExe), "", "", "", false); err == nil || !strings.Contains(err.Error(), "不大于") {
		t.Fatalf("same signer lower build without --force: %v", err)
	}
}
