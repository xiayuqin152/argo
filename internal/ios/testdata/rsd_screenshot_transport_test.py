"""Real pinned pymobiledevice3 against a private fake usbmux/paired TLS device.

The caller provides the Python environment; this test never installs packages.
The fake USB device deliberately refuses CoreDeviceProxy after paired TLS, so
no RSD protocol is implemented here. Network-only selection must fail earlier.
"""

import datetime
import hashlib
import importlib.metadata
import json
import os
from pathlib import Path
import plistlib
import socket
import ssl
import struct
import subprocess
import sys
import tempfile
import threading
import unittest

from cryptography import x509
from cryptography.hazmat.primitives import hashes, serialization
from cryptography.hazmat.primitives.asymmetric import rsa
from cryptography.x509.oid import NameOID

ADAPTER = Path(__file__).resolve().parents[1] / "rsd_screenshot.py"
RECEIPT = None
for option in ("--adapter", "--receipt"):
    if option in sys.argv:
        index = sys.argv.index(option)
        value = Path(sys.argv[index + 1])
        del sys.argv[index:index + 2]
        if option == "--adapter":
            ADAPTER = value
        else:
            RECEIPT = value
RESULTS = []


def read_exact(connection, size):
    result = b""
    while len(result) < size:
        data = connection.recv(size - len(result))
        if not data:
            raise EOFError()
        result += data
    return result


class FakeDevice:
    def __init__(self, directory, transport):
        self.directory = directory
        self.transport = transport
        self.events = []
        self.errors = []
        self.sockets = set()
        self.lock = threading.Lock()
        self.stop = threading.Event()
        self.workers = []
        self.socket = str(directory / "authorized.sock")
        key = rsa.generate_private_key(public_exponent=65537, key_size=2048)
        name = x509.Name([x509.NameAttribute(NameOID.COMMON_NAME, "private-fake-device")])
        now = datetime.datetime.now(datetime.timezone.utc)
        certificate = (x509.CertificateBuilder().subject_name(name).issuer_name(name)
                       .public_key(key.public_key()).serial_number(1)
                       .not_valid_before(now - datetime.timedelta(days=1))
                       .not_valid_after(now + datetime.timedelta(days=1))
                       .sign(key, hashes.SHA256()))
        cert = certificate.public_bytes(serialization.Encoding.PEM)
        private_key = key.private_bytes(serialization.Encoding.PEM, serialization.PrivateFormat.TraditionalOpenSSL,
                                       serialization.NoEncryption())
        self.pair = {"HostID": "host-id", "SystemBUID": "system-buid", "HostCertificate": cert,
                     "HostPrivateKey": private_key, "DeviceCertificate": cert}
        cert_path, key_path = directory / "cert.pem", directory / "key.pem"
        cert_path.write_bytes(cert)
        key_path.write_bytes(private_key)
        self.tls = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
        self.tls.minimum_version = ssl.TLSVersion.TLSv1_2
        self.tls.load_cert_chain(cert_path, key_path)

    def event(self, **value):
        with self.lock:
            self.events.append(value)

    def __enter__(self):
        self.listener = socket.socket(socket.AF_UNIX)
        self.listener.bind(self.socket)
        self.listener.listen()
        self.listener.settimeout(0.1)
        self.acceptor = threading.Thread(target=self.accept)
        self.acceptor.start()
        return self

    def accept(self):
        while not self.stop.is_set():
            try:
                connection, _ = self.listener.accept()
            except socket.timeout:
                continue
            except OSError:
                return
            with self.lock:
                self.sockets.add(connection)
            worker = threading.Thread(target=self.serve, args=(connection,))
            self.workers.append(worker)
            worker.start()

    def serve(self, connection):
        original = connection
        connection.settimeout(5)
        try:
            while True:
                length, version, message, tag = struct.unpack("<IIII", read_exact(connection, 16))
                assert version == 1 and message == 8 and 16 <= length <= 1 << 20
                request = plistlib.loads(read_exact(connection, length - 16))
                operation = request["MessageType"]
                self.event(op=operation, transport=self.transport)
                if operation == "ReadBUID":
                    response = {"BUID": "system-buid"}
                elif operation == "ListDevices":
                    response = {"DeviceList": [{"MessageType": "Attached", "DeviceID": 42,
                                "Properties": {"SerialNumber": "selected-phone", "ConnectionType": self.transport}}]}
                elif operation == "ReadPairRecord":
                    assert request["PairRecordID"] == "selected-phone"
                    response = {"PairRecordData": plistlib.dumps(self.pair)}
                elif operation == "Connect":
                    assert request["DeviceID"] == 42 and socket.ntohs(request["PortNumber"]) == 62078
                    response = {"Number": 0}
                else:
                    raise AssertionError("unexpected usbmux operation " + operation)
                payload = plistlib.dumps({"MessageType": "Result", **response})
                connection.sendall(struct.pack("<IIII", len(payload) + 16, 1, 8, tag) + payload)
                if operation == "Connect":
                    break
            while True:
                length = struct.unpack(">I", read_exact(connection, 4))[0]
                assert length <= 1 << 20
                request = plistlib.loads(read_exact(connection, length))
                operation = request["Request"]
                self.event(op=operation, transport=self.transport, service=request.get("Service"))
                if operation == "QueryType":
                    response = {"Type": "com.apple.mobile.lockdown"}
                elif operation == "GetValue":
                    response = {"Value": {"UniqueDeviceID": "selected-phone", "ProductVersion": "26.6",
                                           "ProductType": "iPhone17,3", "DeviceClass": "iPhone"}}
                elif operation == "StartSession":
                    assert request["HostID"] == "host-id" and request["SystemBUID"] == "system-buid"
                    response = {"SessionID": "session", "EnableSessionSSL": True}
                elif operation == "StartService":
                    assert request["Service"] == "com.apple.internal.devicecompute.CoreDeviceProxy"
                    response = {"Error": "InvalidService"}
                else:
                    raise AssertionError("unexpected lockdown operation " + operation)
                payload = plistlib.dumps({"Request": operation, **response})
                connection.sendall(struct.pack(">I", len(payload)) + payload)
                if operation == "StartSession":
                    connection = self.tls.wrap_socket(connection, server_side=True)
                    with self.lock:
                        self.sockets.add(connection)
        except (EOFError, ConnectionResetError, BrokenPipeError):
            pass
        except Exception as error:
            self.errors.append(type(error).__name__ + ": " + str(error))
        finally:
            connection.close()
            with self.lock:
                self.sockets.discard(connection)
                self.sockets.discard(original)

    def __exit__(self, *args):
        self.stop.set()
        self.listener.close()
        self.acceptor.join(2)
        with self.lock:
            connections = list(self.sockets)
        for connection in connections:
            connection.close()
        for worker in self.workers:
            worker.join(2)
            if worker.is_alive():
                self.errors.append("fake connection worker remains")


class TransportTests(unittest.TestCase):
    def capture(self, transport):
        self.assertEqual(importlib.metadata.version("pymobiledevice3"), "11.52.1")
        with tempfile.TemporaryDirectory(prefix="pmd-usb-selection-") as directory:
            root = Path(directory)
            with FakeDevice(root, transport) as device:
                output = root / "screenshot.png"
                environment = {"HOME": directory, "TMPDIR": directory, "XDG_DATA_HOME": directory,
                               "USBMUXD_SOCKET_ADDRESS": device.socket, "LANG": "C.UTF-8"}
                process = subprocess.run([sys.executable, "-I", str(ADAPTER), "selected-phone", device.socket, str(output)],
                                         env=environment, stdin=subprocess.DEVNULL, capture_output=True, text=True, timeout=15)
                self.assertFalse(output.exists())
            self.assertEqual(device.errors, [])
            receipt = {"case": transport, "preselected_transport": "USB", "helper_list_transport": transport,
                       "adapter_sha256": hashlib.sha256(ADAPTER.read_bytes()).hexdigest(),
                       "return_code": process.returncode, "diagnostic": process.stderr.strip(), "events": device.events}
            RESULTS.append(receipt)
            print(json.dumps(receipt), flush=True)
            return process, device.events

    def test_usb_disappears_with_same_udid_network_only(self):
        process, events = self.capture("Network")
        self.assertEqual(process.returncode, 1)
        self.assertEqual(process.stderr.strip(), "DeviceNotFoundError")
        self.assertNotIn("Connect", [event["op"] for event in events])
        self.assertNotIn("ReadPairRecord", [event["op"] for event in events])

    def test_usb_reaches_paired_tls_and_core_service(self):
        process, events = self.capture("USB")
        self.assertEqual(process.returncode, 1)
        self.assertEqual(process.stderr.strip(), "UserspaceTunnelUnavailableError")
        self.assertTrue(any(event["op"] == "StartSession" for event in events))
        self.assertTrue(any(event["op"] == "StartService" and event["service"] ==
                            "com.apple.internal.devicecompute.CoreDeviceProxy" for event in events))
        self.assertTrue(all(event["transport"] == "USB" for event in events))


if __name__ == "__main__":
    run = unittest.main(exit=False)
    if RECEIPT is not None:
        RECEIPT.write_text(json.dumps(RESULTS, indent=2) + "\n")
    sys.exit(not run.result.wasSuccessful())
