"""leaptls.py — pinned HTTPS to the leap-gateway API, stdlib only.

The API serves HTTPS on a self-signed cert (internal/api/tls.go), so there
is no CA chain to verify. Trust is the cert key's SPKI pin, in the same
"sha256//<base64>" form curl --pinnedpubkey takes. The pin is checked right
after the handshake and BEFORE any request bytes (Authorization included)
are written, so a man in the middle never sees the token.

Where the pin comes from, first match wins:
  1. the explicit `pin` argument (scripts expose it as --tls-pin)
  2. $LEAP_TLS_PIN               (`make tls-pin` prints it)
  3. the node's own cert file     /var/lib/leap/api-cert.pem, when this
                                  runs on the node itself
No pin → an error, never an unpinned connection.
"""

import base64
import hashlib
import http.client
import os
import ssl
import urllib.parse

DEFAULT_CERT_FILE = "/var/lib/leap/api-cert.pem"


class PinError(Exception):
    pass


def _tlv(buf, pos):
    """Return (tag, content_start, content_end) of the DER TLV at pos."""
    tag = buf[pos]
    pos += 1
    n = buf[pos]
    pos += 1
    if n & 0x80:
        count = n & 0x7F
        if count == 0 or count > 4:
            raise PinError("unsupported DER length encoding")
        n = int.from_bytes(buf[pos:pos + count], "big")
        pos += count
    if pos + n > len(buf):
        raise PinError("truncated DER")
    return tag, pos, pos + n


def spki_pin(der):
    """SPKI pin of a DER certificate, as curl --pinnedpubkey spells it.

    Certificate ::= SEQUENCE { tbsCertificate, ... }
    tbsCertificate ::= SEQUENCE { [0] version OPTIONAL, serialNumber,
        signature, issuer, validity, subject, subjectPublicKeyInfo, ... }
    """
    tag, start, _ = _tlv(der, 0)
    if tag != 0x30:
        raise PinError("not a DER certificate")
    tag, tbs, tbs_end = _tlv(der, start)
    if tag != 0x30:
        raise PinError("no tbsCertificate")
    pos = tbs
    tag, _, end = _tlv(der, pos)
    if tag == 0xA0:  # explicit [0] version
        pos = end
    # serialNumber, signature, issuer, validity, subject
    for _ in range(5):
        _, _, end = _tlv(der, pos)
        pos = end
    tag, _, end = _tlv(der, pos)
    if tag != 0x30 or end > tbs_end:
        raise PinError("no subjectPublicKeyInfo")
    digest = hashlib.sha256(der[pos:end]).digest()
    return "sha256//" + base64.b64encode(digest).decode("ascii")


def pin_from_cert_file(path):
    with open(path, "rb") as f:
        pem = f.read().decode("ascii", errors="replace")
    return spki_pin(ssl.PEM_cert_to_DER_cert(pem))


def resolve_pin(pin=None, cert_file=DEFAULT_CERT_FILE):
    pin = (pin or os.environ.get("LEAP_TLS_PIN", "")).strip()
    if not pin and cert_file and os.path.exists(cert_file):
        pin = pin_from_cert_file(cert_file)
    if not pin:
        raise PinError(
            "no TLS pin: pass --tls-pin, or export LEAP_TLS_PIN=$(make -s tls-pin), "
            "or run on the node where " + DEFAULT_CERT_FILE + " exists")
    if not pin.startswith("sha256//"):
        raise PinError("TLS pin must look like sha256//<base64>, got %r" % pin[:20])
    return pin


def split_api(api):
    """Accept https://host:port or bare host:port; refuse plain http."""
    if "://" not in api:
        api = "https://" + api
    u = urllib.parse.urlsplit(api)
    if u.scheme != "https":
        raise PinError("the leap-gateway API is HTTPS-only; got %s://" % u.scheme)
    if not u.hostname:
        raise PinError("no host in %r" % api)
    return u.hostname, u.port or 443, u.path.rstrip("/")


def request(api, path, pin, method="GET", headers=None, body=None, timeout=10):
    """Pinned HTTPS request. Returns (status, body_bytes)."""
    host, port, prefix = split_api(api)
    ctx = ssl.create_default_context()
    # The pin replaces chain + hostname verification, as with curl -k
    # --pinnedpubkey. It is checked below before anything is sent.
    ctx.check_hostname = False
    ctx.verify_mode = ssl.CERT_NONE
    conn = http.client.HTTPSConnection(host, port, timeout=timeout, context=ctx)
    try:
        conn.connect()
        der = conn.sock.getpeercert(binary_form=True)
        if not der:
            raise PinError("server sent no certificate")
        got = spki_pin(der)
        if got != pin:
            raise PinError("TLS pin mismatch for %s:%d: server key is %s, expected %s — "
                           "if the node's key was regenerated, refresh with `make tls-pin`"
                           % (host, port, got, pin))
        conn.request(method, prefix + path, body=body, headers=headers or {})
        resp = conn.getresponse()
        return resp.status, resp.read()
    finally:
        conn.close()
