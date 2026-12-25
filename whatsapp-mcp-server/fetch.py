"""Downloads a file from a public https link, so that it can be sent on WhatsApp.

Files go to store/outgoing/<random>/<name>; the bridge deletes them after 30
days (see mediaclean.go).
"""
import ipaddress
import mimetypes
import os
import re
import secrets
import shutil
import socket
import time
from email.message import Message
from urllib.parse import unquote

import httpx

OUTGOING_DIR = os.path.abspath(os.path.join(
    os.environ.get("WHATSAPP_STORE_DIR", os.path.join(os.path.dirname(os.path.abspath(__file__)), "..", "whatsapp-bridge", "store")),
    "outgoing",
))
MAX_BYTES = 50 * 1024 * 1024
MAX_SECONDS = 60
MAX_REDIRECTS = 5
_IMAGE_EXT = {".jpg", ".jpeg", ".png", ".gif", ".webp"}


class CantFetch(Exception):
    """The link can't be used; the message is user-facing."""


def is_url(text: str) -> bool:
    return re.match(r"https?://", text, re.IGNORECASE) is not None


def _public_ip(host: str, port: int) -> str:
    """An IPv4 address of host. Refuses hosts with any address that isn't public,
    so that a link can't reach the bridge or other services next to this server."""
    try:
        found = {a[4][0] for a in socket.getaddrinfo(host, port, socket.AF_INET, socket.SOCK_STREAM)}
    except (OSError, UnicodeError):
        raise CantFetch(f"Couldn't find the server {host}")
    for ip in map(ipaddress.ip_address, found):
        if not ip.is_global or ip.is_multicast:
            raise CantFetch(f"{host} is not a public address")
    return sorted(found)[0]


def _image_ext(head: bytes) -> str:
    if head.startswith(b"\xff\xd8\xff"):
        return ".jpg"
    if head.startswith(b"\x89PNG\r\n\x1a\n"):
        return ".png"
    if head.startswith((b"GIF87a", b"GIF89a")):
        return ".gif"
    if head[:4] == b"RIFF" and head[8:12] == b"WEBP":
        return ".webp"
    return ""


def _file_name(url: httpx.URL, headers: httpx.Headers, head: bytes) -> str:
    """A safe name whose extension fits the content: the bridge goes by it."""
    disposition = Message()
    disposition["Content-Disposition"] = headers.get("content-disposition", "")
    name = disposition.get_filename() or unquote(url.path)
    name = re.sub(r"[\x00-\x1f\x7f]", "", re.split(r"[/\\]", name)[-1]).strip(". ")
    stem, ext = os.path.splitext(name)
    stem, ext = stem[:60] or "file", ext[:12]
    content_type = headers.get("content-type", "").split(";")[0].strip().lower()
    image = _image_ext(head)
    if image:
        ext = image
    elif ext.lower() in _IMAGE_EXT:
        raise CantFetch("The file at the link isn't a JPEG, PNG, GIF or WebP picture")
    elif not ext:
        ext = mimetypes.guess_extension(content_type) or ""
        if ext in _IMAGE_EXT:
            raise CantFetch("The file at the link isn't a JPEG, PNG, GIF or WebP picture")
    return stem + (ext or ".bin")


def fetch_file(link: str) -> str:
    """Download link and return the local path. Raises CantFetch."""
    deadline = time.monotonic() + MAX_SECONDS
    try:
        url = httpx.URL(link)
        # trust_env=False: a proxy would do its own lookup of the host.
        with httpx.Client(timeout=15, trust_env=False) as client:
            for _ in range(MAX_REDIRECTS + 1):
                if url.scheme != "https" or not url.host:
                    raise CantFetch("Only https links can be used")
                host = url.raw_host.decode("ascii")
                # Connect to the address that was checked, so that a second DNS
                # answer can't lead elsewhere. The certificate is checked for host.
                request = client.build_request(
                    "GET", url.copy_with(host=_public_ip(host, url.port or 443)),
                    headers={"Host": url.netloc.decode("ascii"), "User-Agent": "Mozilla/5.0", "Accept-Encoding": "identity"},
                    extensions={"sni_hostname": host})
                response = client.send(request, stream=True)
                try:
                    if response.is_redirect:
                        url = url.join(response.headers["location"])
                        continue
                    return _save(url, response, deadline)
                finally:
                    response.close()
            raise CantFetch("The link redirects too many times")
    except (httpx.HTTPError, httpx.InvalidURL) as e:
        raise CantFetch(f"Couldn't download the file: {e.__class__.__name__}")


def _save(url: httpx.URL, response: httpx.Response, deadline: float) -> str:
    if response.status_code != 200:
        raise CantFetch(f"Couldn't download the file: the link answered HTTP {response.status_code}")
    if response.headers.get("content-type", "").lower().startswith("text/html"):
        raise CantFetch("The link opens a web page, not a file. Use a direct link to the file itself")
    folder = os.path.join(OUTGOING_DIR, secrets.token_hex(8))
    os.makedirs(folder)
    try:
        partial = os.path.join(folder, "partial")
        size, head = 0, b""
        with open(partial, "wb") as f:
            for chunk in response.iter_bytes(64 * 1024):
                size += len(chunk)
                if size > MAX_BYTES:
                    raise CantFetch(f"The file is larger than {MAX_BYTES // 1024 // 1024} MB")
                if time.monotonic() > deadline:
                    raise CantFetch("The download took too long")
                if len(head) < 16:
                    head += chunk[:16]
                f.write(chunk)
        if not size:
            raise CantFetch("The file at the link is empty")
        path = os.path.join(folder, _file_name(url, response.headers, head))
        os.rename(partial, path)
        return path
    except BaseException:
        shutil.rmtree(folder, ignore_errors=True)
        raise
