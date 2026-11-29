package ios

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"image"
	"image/png"
	"math/big"
	"net"
	"path/filepath"
	"testing"
	"time"

	"howett.net/plist"
)

func testPair(t *testing.T) (pairRecord, tls.Certificate) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	cert := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "paired-device"}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth, x509.ExtKeyUsageServerAuth}}
	der, err := x509.CreateCertificate(rand.Reader, cert, cert, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	identity, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		t.Fatal(err)
	}
	return pairRecord{HostID: "host-id", SystemBUID: "system-buid", HostCertificate: certPEM, HostPrivateKey: keyPEM, DeviceCertificate: certPEM}, identity
}

func TestScreenshotThroughUsbmuxPairSessionTLSAndDeviceLink(t *testing.T) {
	pair, identity := testPair(t)
	pairData, err := plist.Marshal(pair, plist.BinaryFormat)
	if err != nil {
		t.Fatal(err)
	}
	var pngData bytes.Buffer
	png.Encode(&pngData, image.NewRGBA(image.Rect(0, 0, 2, 3)))
	socket := filepath.Join(t.TempDir(), "usbmux.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	failures := make(chan error, 16)
	serve := func(conn net.Conn) error {
		defer conn.Close()
		conn.SetDeadline(time.Now().Add(5 * time.Second))
		tag, body, err := readMuxMessage(conn)
		if err != nil {
			return err
		}
		req, err := parsePlist(body)
		if err != nil {
			return err
		}
		send := func(value PlistDict) error {
			body, err := marshalPlist(value)
			if err == nil {
				_, err = conn.Write(frameUsbmux(body, tag))
			}
			return err
		}
		switch req["MessageType"] {
		case "ListDevices":
			return send(PlistDict{"DeviceList": []any{PlistDict{"DeviceID": uint64(42), "Properties": PlistDict{"SerialNumber": "phone-id", "ConnectionType": "USB", "ProductID": uint64(1)}}}})
		case "ReadPairRecord":
			if req["PairRecordID"] != "phone-id" {
				return fmt.Errorf("wrong pair record")
			}
			return send(PlistDict{"PairRecordData": pairData})
		case "Connect":
			if plistInt(req, "DeviceID") != 42 {
				return fmt.Errorf("wrong device ID")
			}
			port := int(plistInt(req, "PortNumber"))
			port = (port&255)<<8 | port>>8
			if err := send(PlistDict{"Number": uint64(0)}); err != nil {
				return err
			}
			if port == lockdownPort {
				v, err := readServicePlist(conn)
				if err != nil {
					return err
				}
				request := v.(map[string]any)
				if request["Request"] == "GetValue" {
					return writeServicePlist(conn, PlistDict{"Value": PlistDict{"DeviceName": "Test iPhone", "ProductVersion": "16.7"}})
				}
				if request["Request"] != "QueryType" {
					return fmt.Errorf("missing QueryType")
				}
				writeServicePlist(conn, PlistDict{"Type": "com.apple.mobile.lockdown"})
				v, err = readServicePlist(conn)
				if err != nil {
					return err
				}
				request = v.(map[string]any)
				if request["Request"] != "StartSession" || request["HostID"] != "host-id" || request["SystemBUID"] != "system-buid" {
					return fmt.Errorf("missing paired session")
				}
				if err := writeServicePlist(conn, PlistDict{"SessionID": "session", "EnableSessionSSL": true}); err != nil {
					return err
				}
				secure := tls.Server(conn, &tls.Config{Certificates: []tls.Certificate{identity}, MinVersion: tls.VersionTLS12})
				if err := secure.Handshake(); err != nil {
					return err
				}
				v, err = readServicePlist(secure)
				if err != nil {
					return err
				}
				request = v.(map[string]any)
				if request["Service"] != screenshotrService {
					return fmt.Errorf("wrong service")
				}
				return writeServicePlist(secure, PlistDict{"Port": uint64(12345), "EnableServiceSSL": true})
			}
			if port != 12345 {
				return fmt.Errorf("port byte order wrong: %d", port)
			}
			secure := tls.Server(conn, &tls.Config{Certificates: []tls.Certificate{identity}, MinVersion: tls.VersionTLS12})
			if err := secure.Handshake(); err != nil {
				return err
			}
			if err := writeServicePlist(secure, []any{"DLMessageVersionExchange", uint64(400), uint64(0)}); err != nil {
				return err
			}
			v, err := readServicePlist(secure)
			if err != nil {
				return err
			}
			reply := v.([]any)
			if len(reply) != 3 || reply[1] != "DLVersionsOk" {
				return fmt.Errorf("missing DeviceLink handshake")
			}
			writeServicePlist(secure, []any{"DLMessageDeviceReady"})
			v, err = readServicePlist(secure)
			if err != nil {
				return err
			}
			reply = v.([]any)
			if reply[0] != "DLMessageProcessMessage" || reply[1].(map[string]any)["MessageType"] != "ScreenShotRequest" {
				return fmt.Errorf("wrong screenshot request")
			}
			return writeServicePlist(secure, []any{"DLMessageProcessMessage", PlistDict{"MessageType": "ScreenShotReply", "ScreenShotData": pngData.Bytes()}})
		}
		return fmt.Errorf("unexpected mux request")
	}
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				if err := serve(conn); err != nil {
					failures <- err
				}
			}()
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	client := NewScreenshotClient(socket)
	devices, err := client.Devices(ctx)
	if err != nil || len(devices) != 1 || devices[0].UDID != "phone-id" || devices[0].Model != "Test iPhone" {
		t.Fatalf("devices: %+v %v", devices, err)
	}
	shot, err := client.Capture(ctx, "phone-id")
	if err != nil || !bytes.Equal(shot, pngData.Bytes()) {
		t.Fatalf("capture: %v", err)
	}
	select {
	case err := <-failures:
		t.Fatal(err)
	default:
	}
}

func TestPairTLSRejectsADifferentDeviceIdentity(t *testing.T) {
	pair, _ := testPair(t)
	_, impostor := testPair(t)
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	a.SetDeadline(time.Now().Add(2 * time.Second))
	b.SetDeadline(time.Now().Add(2 * time.Second))
	go tls.Server(b, &tls.Config{Certificates: []tls.Certificate{impostor}, MinVersion: tls.VersionTLS12}).Handshake()
	if _, err := pairedTLS(context.Background(), a, pair); err == nil {
		t.Fatal("accepted unpaired device identity")
	}
}
