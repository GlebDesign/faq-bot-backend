"""TXT, Markdown, PDF and DOCX parsing."""
import hashlib
import io
import json
import re
import subprocess
import sys
import zipfile
from dataclasses import asdict, dataclass

from defusedxml import ElementTree
from langchain_text_splitters import RecursiveCharacterTextSplitter

from faq_ai.models import AppError

MAX_SOURCE_BYTES = 10 * 1024 * 1024


class ParseError(AppError):
    def __init__(self, code):
        super().__init__(code, "Ошибка обработки документа: " + code)


@dataclass
class Section:
    text: str
    page: int = 0
    heading: str = ""
    offset: int = 0


def normalize(text):
    return text.replace("\r\n", "\n").replace("\r", "\n").replace("\u00a0", " ")


def parse_bytes(raw: bytes, kind: str) -> list[Section]:
    if not raw or len(raw) > MAX_SOURCE_BYTES:
        raise ParseError("file_size_limit" if raw else "empty_document")
    if kind in {"txt", "md", "text"}:
        try:
            text = normalize(raw.decode("utf-8-sig"))
        except UnicodeDecodeError as exc:
            raise ParseError("invalid_encoding") from exc
        if "\x00" in text:
            raise ParseError("invalid_document")
        sections, heading, offset = [], "", 0
        for paragraph in re.split(r"(\n\s*\n)", text):
            if paragraph.strip():
                first = paragraph.splitlines()[0]
                if kind == "md" and first.startswith("#"):
                    heading = first.lstrip("# ")[:200]
                sections.append(Section(paragraph, heading=heading, offset=offset))
            offset += len(paragraph)
    elif kind == "pdf":
        from pypdf import PdfReader, apply_configuration
        from pypdf.errors import LimitReachedError
        try:
            with apply_configuration(maximum_declared_stream_length=10_000_000,
                    array_based_stream_maximum_output_length=10_000_000,
                    zlib_maximum_output_length=10_000_000, lzw_maximum_output_length=10_000_000,
                    run_length_maximum_output_length=10_000_000, image_maximum_buffer_size=10_000_000,
                    stream_decoding_work_maximum_length=20_000_000, jbig2dec_binary=None):
                reader = PdfReader(io.BytesIO(raw), strict=True)
                if reader.is_encrypted:
                    raise ParseError("encrypted_pdf")
                if len(reader.pages) > 200:
                    raise ParseError("page_limit")
                sections = []
                for i, page in enumerate(reader.pages, 1):
                    # Bound decompressed page streams before extract_text allocates its parse tree.
                    stream = page.get_contents()
                    if stream and len(stream.get_data()) > 10_000_000:
                        raise ParseError("pdf_stream_limit")
                    text = normalize(page.extract_text() or "")
                    if text.strip():
                        sections.append(Section(text, page=i))
                    if sum(len(s.text) for s in sections) > 2_000_000:
                        raise ParseError("text_limit")
        except ParseError:
            raise
        except LimitReachedError as exc:
            raise ParseError("pdf_resource_limit") from exc
        except Exception as exc:
            raise ParseError("corrupt_pdf") from exc
        if not sections:
            raise ParseError("scanned_or_empty_pdf")
    elif kind == "docx":
        try:
            with zipfile.ZipFile(io.BytesIO(raw)) as archive:
                entries = archive.infolist()
                if (len(entries) > 1000 or sum(e.file_size for e in entries) > 25_000_000
                        or any(e.flag_bits & 1 or e.file_size > 10_000_000
                               or e.file_size > max(e.compress_size, 1) * 100 for e in entries)):
                    raise ParseError("unsafe_docx_archive")
                if "word/vbaProject.bin" in archive.namelist():
                    raise ParseError("unsupported_macros")
                body = ElementTree.fromstring(archive.read("word/document.xml"))
            ns = {"w": "http://schemas.openxmlformats.org/wordprocessingml/2006/main"}
            sections, heading, offset = [], "", 0
            # Document-order paragraphs include table cells, without extracting files.
            for paragraph in body.findall(".//w:p", ns):
                text = normalize("".join(n.text or "" for n in paragraph.findall(".//w:t", ns)))
                style = paragraph.find("w:pPr/w:pStyle", ns)
                if style is not None and "heading" in str(style.attrib).lower():
                    heading = text[:200]
                if text.strip():
                    sections.append(Section(text, heading=heading, offset=offset))
                    offset += len(text) + 1
        except ParseError:
            raise
        except Exception as exc:
            raise ParseError("corrupt_docx") from exc
    else:
        raise ParseError("unsupported_format")
    sections = [s for s in sections if s.text.strip()]
    if not sections:
        raise ParseError("empty_document")
    if sum(len(s.text) for s in sections) > 2_000_000:
        raise ParseError("text_limit")
    return sections


def parse_isolated(raw, kind, timeout=20):
    if len(raw) > MAX_SOURCE_BYTES:
        raise ParseError("file_size_limit")
    try:
        process = subprocess.run([sys.executable, "-m", "faq_ai.parsers", kind], input=raw,
                                 stdout=subprocess.PIPE, stderr=subprocess.DEVNULL, timeout=timeout)
    except OSError as exc:
        raise ParseError("parser_unavailable") from exc
    except subprocess.TimeoutExpired as exc:
        raise ParseError("parse_timeout") from exc
    try:
        result = json.loads(process.stdout)
        if process.returncode or "error" in result:
            raise ParseError(result.get("error", "parse_failed"))
        return [Section(**s) for s in result["sections"]]
    except (ValueError, KeyError, TypeError) as exc:
        raise ParseError("parse_failed") from exc


def chunks_for(sections, document_id, version, chunk_size=800, overlap=120):
    splitter = RecursiveCharacterTextSplitter(chunk_size=chunk_size, chunk_overlap=overlap, add_start_index=True)
    result = []
    for section in sections:
        for part in splitter.create_documents([section.text]):
            number = len(result)
            content = part.page_content
            key = hashlib.sha256(f"{document_id}:{version}:{number}:{content}".encode()).hexdigest()
            result.append({"chunk_id": key, "number": number, "content": content,
                           "page": section.page, "heading": section.heading,
                           "start_char": section.offset + part.metadata["start_index"]})
            if len(result) > 1000:
                raise ParseError("chunk_limit")
    if not result:
        raise ParseError("empty_document")
    return result


if __name__ == "__main__":
    # Linux can cap virtual memory. macOS and Windows use parser limits and the subprocess deadline.
    if sys.platform.startswith("linux"):
        import resource
        limits = resource.getrlimit(resource.RLIMIT_AS)
        ceiling = min([512 * 1024 * 1024, *(limit for limit in limits if limit != resource.RLIM_INFINITY)])
        resource.setrlimit(resource.RLIMIT_AS, (ceiling, ceiling))
    try:
        data = sys.stdin.buffer.read(MAX_SOURCE_BYTES + 1)
        sections = parse_bytes(data, sys.argv[1])
        sys.stdout.buffer.write(json.dumps({"sections": [asdict(s) for s in sections]}, ensure_ascii=False).encode())
    except ParseError as error:
        sys.stdout.buffer.write(json.dumps({"error": error.code}).encode())
        sys.exit(2)
