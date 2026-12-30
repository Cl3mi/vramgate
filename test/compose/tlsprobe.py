"""TLS probe of the compose test, run in a throwaway container on the
control network (the LiteLLM image: the stack's only image with Python).

    tlsprobe.py tcp HOST PORT
        "open" if a TCP connection succeeds, else "error: ...".
    tlsprobe.py http HOST PORT [CERTDIR]
        GET /v1/models over TLS, verifying the server against /ca.pem and its
        DNS name HOST, with CERTDIR/current/{cert,key}.pem as the client
        certificate if given; the status line, or "error: ...".
    tlsprobe.py serial HOST PORT CERTDIR
        The serial number (hex) of the certificate the server presents.
    tlsprobe.py get HOST PORT PATH [CERTDIR]
        GET PATH as in http; the status line, then the body (for /metrics:
        the scrape that promtool checks).

TLSPROBE_NAME, if set, is the DNS name to verify instead of HOST (Tempo's
sidecar is traces on the control network; its leaf names tempo).

Always exits 0: the caller compares the output.
"""

import http.client
import os
import socket
import ssl
import sys


def context(certdir):
    ctx = ssl.SSLContext(ssl.PROTOCOL_TLS_CLIENT)
    ctx.load_verify_locations("/ca.pem")
    if certdir:
        ctx.load_cert_chain(certdir + "/current/cert.pem", certdir + "/current/key.pem")
    return ctx


def get(host, port, path, certdir):
    conn = http.client.HTTPSConnection(host, port, timeout=10, context=context(certdir))
    try:
        conn.request("GET", path)
        resp = conn.getresponse()
        body = resp.read().decode(errors="replace")
        return "HTTP/1.1 %d %s\n%s" % (resp.status, resp.reason, body)
    finally:
        conn.close()


def main():
    mode, host, port = sys.argv[1], sys.argv[2], int(sys.argv[3])
    if mode == "get":
        try:
            return get(host, port, sys.argv[4], sys.argv[5] if len(sys.argv) > 5 else "")
        except (OSError, ssl.SSLError, http.client.HTTPException) as e:
            return "error: %s: %s" % (type(e).__name__, e)
    certdir = sys.argv[4] if len(sys.argv) > 4 else ""
    try:
        with socket.create_connection((host, port), timeout=5) as sock:
            if mode == "tcp":
                return "open"
            name = os.environ.get("TLSPROBE_NAME") or host
            with context(certdir).wrap_socket(sock, server_hostname=name) as tls:
                if mode == "serial":
                    return tls.getpeercert()["serialNumber"]
                tls.sendall(b"GET /v1/models HTTP/1.1\r\nHost: " + host.encode() + b"\r\nConnection: close\r\n\r\n")
                # With TLS 1.3 the server checks the client certificate after
                # the client's handshake is done: a refusal is an alert here.
                data = tls.recv(4096)
                if not data:
                    return "error: connection closed without a response"
                return data.split(b"\r\n", 1)[0].decode(errors="replace")
    except (OSError, ssl.SSLError) as e:
        return "error: %s: %s" % (type(e).__name__, e)


print(main())
