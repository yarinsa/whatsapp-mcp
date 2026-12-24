"""Turns WhatsApp documents into content an MCP client can read."""

import io
import os
import re
import threading
import zipfile
from typing import List, Union
from xml.etree import ElementTree

import pypdfium2 as pdfium

# Limits per call, so that one document can't fill the model's context.
MAX_CHARS = 30_000
MAX_PAGE_IMAGES = 5
# A page with less text than this is taken for a scan and shown as an image.
MIN_PAGE_TEXT = 40
IMAGE_SIDE = 1568
# Senders choose these files: don't unpack more than this from one of them.
MAX_UNPACKED = 50 * 1024 * 1024

_TEXT_EXT = {".txt", ".csv", ".tsv", ".md", ".json", ".xml", ".html", ".htm", ".svg", ".log",
             ".yaml", ".yml", ".ics", ".vcf", ".srt", ".rtf"}
_pdfium_lock = threading.Lock()  # PDFium isn't thread-safe

Part = Union[str, bytes]  # text, or a JPEG


class Unreadable(Exception):
    """The document can't be read; the message says why."""


def read_document(path: str, page: int = 1) -> List[Part]:
    """Read a document as text, with scanned PDF pages as JPEGs.

    page is the PDF page to start from, or for other documents, the part of the
    text to return. When there is more, the last item says how to get it.
    """
    page = max(page, 1)
    ext = os.path.splitext(path)[1].lower()
    try:
        if ext == ".pdf":
            with _pdfium_lock:
                return _read_pdf(path, page)
        if ext in _OFFICE:
            return _text_part(_OFFICE[ext](_Zip(path)), page)
        if ext in _TEXT_EXT:
            if os.path.getsize(path) > MAX_UNPACKED:
                raise Unreadable("the file is too large")
            with open(path, "rb") as f:
                return _text_part(_decode(f.read()), page)
    except (pdfium.PdfiumError, zipfile.BadZipFile, ElementTree.ParseError, KeyError, ValueError) as e:
        raise Unreadable(f"the file is damaged or password-protected ({e})") from e
    raise Unreadable(f"{ext or 'this'} files can't be read here")


def _decode(raw: bytes) -> str:
    if raw.startswith((b"\xff\xfe", b"\xfe\xff")):
        return raw.decode("utf-16", "replace")
    try:
        return raw.decode("utf-8-sig")
    except UnicodeDecodeError:
        return raw.decode("cp1255", "replace")  # Hebrew Windows


def _text_part(text: str, part: int) -> List[Part]:
    parts = max(1, -(-len(text) // MAX_CHARS))
    if part > parts:
        raise Unreadable(f"there is no part {part}; the document has {parts}")
    out: List[Part] = [text[(part - 1) * MAX_CHARS:part * MAX_CHARS] or "(no text)"]
    if part < parts:
        out.append(f"[Part {part} of {parts}. Call again with page={part + 1} for more.]")
    return out


def _read_pdf(path: str, first: int) -> List[Part]:
    pdf = pdfium.PdfDocument(path)
    try:
        total = len(pdf)
        if first > total:
            raise Unreadable(f"there is no page {first}; the document has {total}")
        out: List[Part] = []
        chars = images = 0
        for n in range(first, total + 1):
            page = pdf[n - 1]
            text = page.get_textpage().get_text_range().replace("\r\n", "\n").strip()
            scanned = len(text) < MIN_PAGE_TEXT
            if n > first and (chars + len(text) > MAX_CHARS or (scanned and images == MAX_PAGE_IMAGES)):
                out.append(f"[Stopped before page {n} of {total}. Call again with page={n} for more.]")
                break
            if len(text) > MAX_CHARS:
                text = text[:MAX_CHARS] + "\n[The rest of this page was cut]"
            out.append(f"[Page {n} of {total}]\n{text}".rstrip())
            chars += len(text)
            if scanned:
                out.append(_page_jpeg(page))
                images += 1
        return out
    finally:
        pdf.close()


def _page_jpeg(page) -> bytes:
    buf = io.BytesIO()
    scale = IMAGE_SIDE / max(*page.get_size(), 1)
    page.render(scale=scale).to_pil().convert("RGB").save(buf, "JPEG", quality=80)
    return buf.getvalue()


class _Zip:
    """The XML files in an Office document, with a cap on the total unpacked size."""

    def __init__(self, path: str):
        self._zip = zipfile.ZipFile(path)
        self._left = MAX_UNPACKED

    def names(self, pattern: str) -> List[str]:
        """Names matching pattern, ordered by the number in its first group."""
        found = [(int(m[1]), n) for n in self._zip.namelist() if (m := re.fullmatch(pattern, n))]
        return [n for _, n in sorted(found)]

    def has(self, name: str) -> bool:
        return name in self._zip.namelist()

    def xml(self, name: str) -> ElementTree.Element:
        with self._zip.open(name) as f:
            raw = f.read(self._left + 1)
        self._left -= len(raw)
        if self._left < 0:
            raise Unreadable("the file is too large")
        if b"<!DOCTYPE" in raw:  # Office never writes one; entities can blow up memory
            raise Unreadable("the file has unexpected content")
        return ElementTree.fromstring(raw)


def _tag(el: ElementTree.Element) -> str:
    return el.tag.rpartition("}")[2]


def _paragraphs(root: ElementTree.Element) -> str:
    """Text of Word and PowerPoint XML, one line per paragraph."""
    lines = []
    for p in root.iter():
        if _tag(p) != "p":
            continue
        lines.append("".join((e.text or "") if _tag(e) == "t" else {"tab": "\t", "br": "\n"}.get(_tag(e), "")
                             for e in p.iter()))
    return "\n".join(lines).strip()


def _docx(z: _Zip) -> str:
    return _paragraphs(z.xml("word/document.xml"))


def _pptx(z: _Zip) -> str:
    slides = z.names(r"ppt/slides/slide(\d+)\.xml")
    return "\n\n".join(f"[Slide {i}]\n{_paragraphs(z.xml(n))}" for i, n in enumerate(slides, 1))


def _xlsx(z: _Zip) -> str:
    """Cells as "A1=value", one line per row. Dates come out as Excel's day numbers."""
    def text(el):
        return "".join(t.text or "" for t in el.iter() if _tag(t) == "t")

    shared = [text(si) for si in z.xml("xl/sharedStrings.xml")] if z.has("xl/sharedStrings.xml") else []
    sheets = []
    for i, name in enumerate(z.names(r"xl/worksheets/sheet(\d+)\.xml"), 1):
        rows = []
        for row in (e for e in z.xml(name).iter() if _tag(e) == "row"):
            cells = []
            for c in row:
                value = next((v.text or "" for v in c if _tag(v) == "v"), "")
                if c.get("t") == "s" and value:
                    value = shared[int(value)] if int(value) < len(shared) else ""
                elif c.get("t") == "inlineStr":
                    value = text(c)
                if value:
                    cells.append(f"{c.get('r', '')}={value}")
            if cells:
                rows.append("\t".join(cells))
        sheets.append(f"[Sheet {i}]\n" + "\n".join(rows))
    return "\n\n".join(sheets)


_OFFICE = {".docx": _docx, ".pptx": _pptx, ".xlsx": _xlsx}
