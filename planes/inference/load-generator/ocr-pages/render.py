"""Render the olmOCR-Bench PDFs into the page images the ocr-pages workload reads.

A person runs this once, and publishes its output as the OnPrem AI model storage
repository ``onprem-ai--olmOCR-bench--pages-200dpi``; it never runs on an inference node or
in a release build. Every olmOCR-Bench PDF is a single page.

The settings are the workload's (WORKLOADS.md, "OCR workloads"): 200 DPI, the longest side
at most 1,540 px (Lanczos), JPEG quality 95 with no chroma subsampling, rendered by
pypdfium2. The output holds one JPEG per page under its category's directory, the
dataset's license and attribution, and ``SHA256SUMS`` listing every file. The script
prints the sha256 of ``SHA256SUMS``: the digest the workload pins.

Usage, from this directory:

    uv run --frozen python render.py <olmOCR-Bench bench_data/pdfs directory> <output directory>
"""

import hashlib
import io
import sys
from pathlib import Path

import pypdfium2
from PIL import Image

#: The olmOCR-Bench commit the PDFs come from.
SOURCE_COMMIT = "54a96a6fb6a2bd3b297e59869491db4d3625b711"
DPI = 200
LONGEST_SIDE_PIXELS = 1540
JPEG_QUALITY = 95
EXPECTED_PAGES = 1403

ATTRIBUTION = f"""olmOCR-Bench page images

The page images in this directory are rendered from the PDFs of olmOCR-Bench
(https://huggingface.co/datasets/allenai/olmOCR-bench), commit {SOURCE_COMMIT},
directory bench_data/pdfs, by the Allen Institute for AI.

olmOCR-Bench is licensed under the Open Data Commons Attribution License (ODC-By)
v1.0: https://opendatacommons.org/licenses/by/1-0/

Rendering: pypdfium2 at {DPI} DPI, the longest side scaled to at most
{LONGEST_SIDE_PIXELS} pixels with Lanczos, saved as JPEG quality {JPEG_QUALITY}
without chroma subsampling. The text, layout and content of every page are
the source documents' own.
"""


def render_page(pdf_path: Path) -> bytes:
    """One single-page PDF as JPEG bytes."""
    document = pypdfium2.PdfDocument(pdf_path)
    try:
        if len(document) != 1:
            raise ValueError(f"{pdf_path} has {len(document)} pages; every olmOCR-Bench PDF has one")
        bitmap = document[0].render(scale=DPI / 72)
        image = bitmap.to_pil().convert("RGB")
    finally:
        document.close()
    longest = max(image.size)
    if longest > LONGEST_SIDE_PIXELS:
        factor = LONGEST_SIDE_PIXELS / longest
        image = image.resize(
            (max(1, round(image.width * factor)), max(1, round(image.height * factor))),
            Image.Resampling.LANCZOS,
        )
    output = io.BytesIO()
    image.save(output, format="JPEG", quality=JPEG_QUALITY, subsampling=0, optimize=False)
    return output.getvalue()


def main(source: Path, destination: Path) -> int:
    pdfs = sorted(path for path in source.rglob("*.pdf") if path.is_file())
    if len(pdfs) != EXPECTED_PAGES:
        print(f"{source} holds {len(pdfs)} PDFs; olmOCR-Bench at {SOURCE_COMMIT} has {EXPECTED_PAGES}", file=sys.stderr)
        return 1
    if destination.exists() and any(destination.iterdir()):
        print(f"{destination} is not empty; render into an empty directory", file=sys.stderr)
        return 1
    sums: list[tuple[str, str]] = []
    for index, pdf in enumerate(pdfs, start=1):
        relative = pdf.relative_to(source).with_suffix(".jpg")
        target = destination / relative
        target.parent.mkdir(parents=True, exist_ok=True)
        content = render_page(pdf)
        target.write_bytes(content)
        sums.append((hashlib.sha256(content).hexdigest(), relative.as_posix()))
        if index % 100 == 0:
            print(f"rendered {index}/{len(pdfs)}", file=sys.stderr)
    attribution = ATTRIBUTION.encode("utf-8")
    (destination / "ATTRIBUTION.txt").write_bytes(attribution)
    sums.append((hashlib.sha256(attribution).hexdigest(), "ATTRIBUTION.txt"))
    listing = "".join(f"{digest}  {relative}\n" for digest, relative in sorted(sums, key=lambda entry: entry[1]))
    (destination / "SHA256SUMS").write_text(listing, encoding="utf-8")
    print(hashlib.sha256(listing.encode("utf-8")).hexdigest())
    return 0


if __name__ == "__main__":
    if len(sys.argv) != 3:
        print(__doc__, file=sys.stderr)
        sys.exit(2)
    sys.exit(main(Path(sys.argv[1]), Path(sys.argv[2])))
