#!/usr/bin/env python3
"""Publish one JSON message, read from stdin, to the nats-mqtt leaf.

Usage: mqtt-publish.py <mqtt-user> <password-file> <topic> < payload.json
"""
import json
import socket
import ssl
import struct
import sys

HOST = "mqtt.skaal.dev"
PORT = 8883


def utf8(s):
    b = s.encode()
    return struct.pack(">H", len(b)) + b


def packet(header, body):
    n, length = len(body), b""
    while True:
        n, digit = divmod(n, 128)
        length += bytes([digit | (0x80 if n else 0)])
        if not n:
            return bytes([header]) + length + body


def main():
    user, password_file, topic = sys.argv[1:4]
    payload = json.dumps(json.load(sys.stdin)).encode()
    with open(password_file) as f:
        password = f.read().strip()

    ctx = ssl.create_default_context()
    with socket.create_connection((HOST, PORT), timeout=15) as raw:
        with ctx.wrap_socket(raw, server_hostname=HOST) as sock:
            # A client ID per topic, so this never kicks host-power-mqtt's session off.
            client_id = f"{user}-{topic.replace('/', '-')}"
            sock.sendall(packet(0x10, utf8("MQTT") + bytes([4, 0xC2]) + struct.pack(">H", 60)
                                + utf8(client_id) + utf8(user) + utf8(password)))
            ack = sock.recv(4)
            if len(ack) != 4 or ack[3] != 0:
                sys.exit(f"MQTT CONNECT refused: {ack!r}")
            sock.sendall(packet(0x30, utf8(topic) + payload))
            sock.sendall(b"\xe0\x00")


if __name__ == "__main__":
    main()
