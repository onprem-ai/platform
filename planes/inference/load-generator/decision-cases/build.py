"""Build the case set the decision workloads read, from JevBench at a pinned revision.

A person runs this once, checks the licenses in the ATTRIBUTION.txt it writes, and
publishes its output as the OnPrem AI model storage repository
``onprem-ai--decision-cases--v1``; it never runs on an inference node or in a release
build. The workloads are in WORKLOADS.md ("Decision workloads").

JevBench (the Hugging Face dataset ``Leanmcp/jevbench``) holds typed decision cases built
from public datasets: each row is one question about one state, with its gold answer, its
source's pinned revision and its source's license. This script turns its rows into the
requests of the OpenAI Decisions API (``POST /v1/decisions``):

- The row's ``state`` (a JSON object) becomes the request's ``input``, as JSON text.
- A ``noul`` question becomes a ``predicate`` with the row's instructions; its gold answer
  is true or false.
- A ``choice`` question becomes a ``choice`` whose values are the row's option keys, in
  the row's order, each with the option's text as its description; its gold answer is one
  of the values. Line breaks inside an option's text become spaces: a description is one
  line.
- A choice with more than 16 options (BANKING77 has 77) is cut to 16: the gold option and
  15 others, drawn with a seed made of this script's seed and the case id, in the row's
  order. Decision models take a limited number of options (16 for the smallest limit we
  serve), and a case a model refuses measures nothing. Its group is named
  ``banking77-16``, because its scores do not compare with BANKING77 at 77 options.
- A row with an image carries it inline, as a data URL.

Left out: SST-5, the only slice of ``score`` questions, because its source states no
license and JevBench withholds its text. A row that is not marked redistributable stops
the build.

A case's license is the one its source's own authors state. JevBench names the license
of the Hugging Face copy it read, and a copy can carry another label than the authors
give their work: where they differ, ``ORIGINAL_SOURCES`` holds the authors' license and
where they state it, the cases carry that license, and ATTRIBUTION.txt names both. A
license that forbids commercial use is named as such there, so nobody who downloads the
set takes it for free of conditions.

The output holds ``text-cases.jsonl`` and ``image-cases.jsonl`` (one JSON object per line,
ordered by ``id``), ``ATTRIBUTION.txt`` (the sources, their revisions and their licenses),
and ``SHA256SUMS`` listing the three. The script prints the sha256 of ``SHA256SUMS``.

It needs only Python's standard library. Usage (the downloads, about 70 MB, are kept in
the first directory; the case files are checked against the sha256 pinned below, and
every file is read at the pinned revision):

    python3 build.py <download directory> <output directory>
"""

import base64
import hashlib
import json
import random
import sys
import urllib.parse
import urllib.request
from pathlib import Path
from typing import Any

JEVBENCH_REPOSITORY = "Leanmcp/jevbench"
JEVBENCH_REVISION = "ed50fe0381714d1c0273cbe03cece755b25d586b"
SEED = 1
#: The most options a choice keeps.
MAX_CHOICES = 16

#: The slices read, and the sha256 of each one's case file at the pinned revision.
TEXT_SLICES: dict[str, str] = {
    "aegis2": "ee1f64f47cc1045e90c5d142938a2b90de0e5d757421ec281617b897655213c7",
    "aegis2_response": "f917b7905af66b81b4cfdaa31023afddbcf91fd6e14539ca8a086712b15c5175",
    "atbench500": "de990d158b7b0d16c48090ab34a2f1d0c5bcc697509149e63ec067d6aa51cf95",
    "banking77": "116447a14d0c5c7db22e0d53cbf82278baf45f938a6c5e05bacfde5c47851af8",
    "jailbreak_classification": "2c2a7790f540733c7bfef45b630dc63ba33c64f5ec2693842ffaebe5e1a0839a",
    "medmcqa": "67a10f492d5d5888810db65acb1fd65d5d5920a50ac39079e123ce3e0acc787f",
    "medqa_usmle": "76e1b08ed406c06ecbc9c01c3e9d6d339becc2a1df88bb70adb5dd251eb90856",
    "mmlu_pro": "ced07b20f653efc3a1ced606d4d65140f6cc425ed6efa8ff18ef041205fa36aa",
    "prompt_injections": "f0d7709f1b5a276ac35e34ad4eed0c0ad1a97a33b040515c38fd56ac18d400d3",
    "pubmedqa": "2f6831bd0c6d442c63123063ffe0beb0662250ec7e4a971c6f3c64538f6d307c",
    "scienceqa_text": "f09070ff6eaa3b984e38eba280a2447e27075f53b22dedb7e92d315cd13b698c",
}
IMAGE_SLICES: dict[str, str] = {
    "scienceqa_image": "7a488c10205b28fd37be994e7ede874fe261326aea3dfba54e5b60304f12071b",
    "vqa_rad": "5bf1dd9925b9ef50cc62a1654fdf7e4040ce9292f2021aeeb4124aad0350a077",
}

#: The sources whose own authors state another license than the Hugging Face copy that
#: JevBench read carries, by that copy's repository. The authors' statement is the one
#: that holds: the cases carry ``license``, and ATTRIBUTION.txt quotes ``statement`` with
#: ``url``, where it was read (2026-12-01).
ORIGINAL_SOURCES: dict[str, dict[str, str]] = {
    "derek-thomas/ScienceQA": {
        "name": "ScienceQA (Lu et al., Learn to Explain: Multimodal Reasoning via Thought Chains for Science Question Answering, NeurIPS 2022)",
        "url": "https://github.com/lupantech/ScienceQA",
        "license": "cc-by-nc-sa-4.0",
        "statement": (
            "The ScienceQA dataset is licensed under a Creative Commons "
            "Attribution-NonCommercial-ShareAlike 4.0 International License."
        ),
        "license_url": "https://creativecommons.org/licenses/by-nc-sa/4.0/",
        "copy_license": "cc-by-sa-4.0",
    },
}

IMAGE_MEDIA_TYPES = {".jpg": "image/jpeg", ".jpeg": "image/jpeg", ".png": "image/png"}


def license_of(row: dict[str, Any]) -> str:
    """The license of a row's case: the one its source's own authors state. JevBench's
    label is the Hugging Face copy's; a copy whose label ``ORIGINAL_SOURCES`` does not
    expect stops the build, because then the entry there was checked against another
    state of the copy."""
    original = ORIGINAL_SOURCES.get(row["hf_repo"])
    if original is None:
        return row["license"]
    if row["license"] != original["copy_license"]:
        raise SystemExit(
            f"case {row['case_id']}: the copy {row['hf_repo']} is labelled {row['license']!r}, and "
            f"ORIGINAL_SOURCES expects {original['copy_license']!r}: check the authors' license again"
        )
    return original["license"]


def download(directory: Path, relative: str) -> Path:
    """One file of JevBench at the pinned revision, kept in the download directory."""
    target = directory / relative
    if target.exists():
        return target
    target.parent.mkdir(parents=True, exist_ok=True)
    url = (
        f"https://huggingface.co/datasets/{JEVBENCH_REPOSITORY}/resolve/"
        f"{JEVBENCH_REVISION}/{urllib.parse.quote(relative)}"
    )
    request = urllib.request.Request(url, headers={"User-Agent": "decision-cases-build"})
    with urllib.request.urlopen(request, timeout=120) as response:  # noqa: S310 - a fixed https URL
        content = response.read()
    partial = target.with_name(target.name + ".part")
    partial.write_bytes(content)
    partial.replace(target)
    return target


def case_rows(directory: Path, slice_name: str, pinned_sha256: str) -> list[dict[str, Any]]:
    path = download(directory, f"cases/{slice_name}.jsonl")
    content = path.read_bytes()
    found = hashlib.sha256(content).hexdigest()
    if found != pinned_sha256:
        raise SystemExit(
            f"{path} has sha256 {found}, and this script reads the file with sha256 {pinned_sha256}: "
            "the cases differ from the ones this script was written for"
        )
    return [json.loads(line) for line in content.decode("utf-8").splitlines() if line.strip()]


def one_line(text: str) -> str:
    return " ".join(str(text).split())


def question_of(row: dict[str, Any]) -> tuple[dict[str, Any], Any, bool]:
    """The row's question in the Decisions API's shape, its gold answer, and whether its
    options were cut to MAX_CHOICES."""
    question = row["question"]
    instructions = question["instructions"]
    kind = question["type"]
    if kind == "noul":
        if not isinstance(row["gold"], bool):
            raise SystemExit(f"case {row['case_id']}: the gold answer of a yes/no question is not true or false")
        return {"type": "predicate", "instructions": instructions}, row["gold"], False
    if kind != "choice":
        raise SystemExit(f"case {row['case_id']}: question type {kind!r} is not one this script converts")
    options = list(question["criteria"].items())
    gold = row["gold"]
    keys = [key for key, _ in options]
    if gold not in keys:
        raise SystemExit(f"case {row['case_id']}: the gold answer {gold!r} is not one of its options")
    cut = len(options) > MAX_CHOICES
    if cut:
        others = [key for key in keys if key != gold]
        kept = set(random.Random(f"{SEED}:{row['case_id']}").sample(others, MAX_CHOICES - 1)) | {gold}
        options = [(key, text) for key, text in options if key in kept]
    choices = [{"value": one_line(key), "description": one_line(text)} for key, text in options]
    return {"type": "choice", "instructions": instructions, "choices": choices}, one_line(gold), cut


def image_data_url(directory: Path, relative: str) -> str:
    media_type = IMAGE_MEDIA_TYPES.get(Path(relative).suffix.lower())
    if media_type is None:
        raise SystemExit(f"the image {relative} is not a JPEG or a PNG")
    content = download(directory, relative).read_bytes()
    return f"data:{media_type};base64,{base64.b64encode(content).decode('ascii')}"


def cases_of(directory: Path, slices: dict[str, str], sources: dict[str, dict[str, Any]]) -> list[dict[str, Any]]:
    cases: list[dict[str, Any]] = []
    for slice_name, pinned_sha256 in slices.items():
        for row in case_rows(directory, slice_name, pinned_sha256):
            if row.get("redistributable") is not True:
                raise SystemExit(f"case {row['case_id']} is not marked redistributable: it cannot be published")
            question, gold, cut = question_of(row)
            group = f"{slice_name}-{MAX_CHOICES}" if cut else slice_name
            license_name = license_of(row)
            case: dict[str, Any] = {
                "id": row["case_id"],
                "group": group,
                "license": license_name,
                "input": json.dumps(row["state"], ensure_ascii=False),
            }
            if row.get("image_path"):
                case["image"] = image_data_url(directory, row["image_path"])
            case["question"] = question
            case["gold"] = gold
            cases.append(case)
            source = sources.setdefault(
                group, {"repository": row["hf_repo"], "revision": row["revision"], "license": license_name, "cases": 0}
            )
            if (source["repository"], source["revision"], source["license"]) != (
                row["hf_repo"],
                row["revision"],
                license_name,
            ):
                raise SystemExit(f"group {group} mixes sources or licenses: case {row['case_id']} differs")
            source["cases"] += 1
    groups = {case["group"] for case in cases}
    for slice_name in slices:
        if slice_name in groups and f"{slice_name}-{MAX_CHOICES}" in groups:
            raise SystemExit(f"slice {slice_name} has cases with and without cut options: one group must hold them all")
    ids = [case["id"] for case in cases]
    if len(ids) != len(set(ids)):
        raise SystemExit("two cases share an id")
    return sorted(cases, key=lambda case: case["id"])


def jsonl(cases: list[dict[str, Any]]) -> bytes:
    return "".join(json.dumps(case, ensure_ascii=False) + "\n" for case in cases).encode("utf-8")


def attribution(sources: dict[str, dict[str, Any]]) -> bytes:
    lines = [
        "Decision case set",
        "",
        "Typed decision cases for measuring decision models, built by",
        "planes/inference/load-generator/decision-cases/build.py from JevBench",
        f"(https://huggingface.co/datasets/{JEVBENCH_REPOSITORY}, revision {JEVBENCH_REVISION}).",
        "JevBench derives its cases from the public datasets below. Every case keeps the license of",
        "its source, named in the case's \"license\" field; the licenses do not merge. The license named",
        "is the one the source's own authors state.",
        "",
        "Changes made to JevBench's rows: the state is written as JSON text, the question is written",
        "in the shape of the OpenAI Decisions API, line breaks inside an option's text are spaces, and",
        f"a choice with more than {MAX_CHOICES} options keeps {MAX_CHOICES} of them (groups named <slice>-{MAX_CHOICES}).",
        "",
        "Group | Cases | License | Source dataset (Hugging Face) | Revision",
    ]
    for group in sorted(sources):
        source = sources[group]
        lines.append(
            f"{group} | {source['cases']} | {source['license']} | {source['repository']} | {source['revision']}"
        )
    used = sorted({source["repository"] for source in sources.values()} & set(ORIGINAL_SOURCES))
    if used:
        lines += [
            "",
            "Original sources",
            "",
            "The Hugging Face copy of a dataset can carry another license label than the dataset's own",
            "authors state. For the datasets below, the license in the table above and in the cases is",
            "the authors' license, and this is where they state it.",
        ]
    for repository in used:
        original = ORIGINAL_SOURCES[repository]
        groups = sorted(group for group, source in sources.items() if source["repository"] == repository)
        lines += [
            "",
            f"{original['name']}",
            f"  Groups: {', '.join(groups)}",
            f"  Original source: {original['url']}",
            f"  License: {original['license']} ({original['license_url']})",
            f"  The authors' statement: \"{original['statement']}\"",
            f"  The Hugging Face copy {repository} is labelled {original['copy_license']}.",
        ]
        if "-nc" in original["license"]:
            lines.append(
                "  This license does not allow commercial use. Whoever uses these cases must judge whether"
            )
            lines.append("  their use is non-commercial; the other groups carry no such condition.")
    return ("\n".join(lines) + "\n").encode("utf-8")


def main(downloads: Path, destination: Path) -> int:
    sources: dict[str, dict[str, Any]] = {}
    text_cases = cases_of(downloads, TEXT_SLICES, sources)
    image_cases = cases_of(downloads, IMAGE_SLICES, sources)
    files = {
        "ATTRIBUTION.txt": attribution(sources),
        "image-cases.jsonl": jsonl(image_cases),
        "text-cases.jsonl": jsonl(text_cases),
    }
    destination.mkdir(parents=True, exist_ok=True)
    for name, content in files.items():
        (destination / name).write_bytes(content)
    sums = "".join(f"{hashlib.sha256(content).hexdigest()}  {name}\n" for name, content in sorted(files.items()))
    (destination / "SHA256SUMS").write_text(sums, encoding="utf-8")
    print(f"text cases: {len(text_cases)}")
    print(f"image cases: {len(image_cases)}")
    for group in sorted(sources):
        print(f"  {group}: {sources[group]['cases']} ({sources[group]['license']})")
    print(f"sha256 of SHA256SUMS: {hashlib.sha256(sums.encode('utf-8')).hexdigest()}")
    return 0


if __name__ == "__main__":
    if len(sys.argv) != 3:
        print(__doc__, file=sys.stderr)
        raise SystemExit(2)
    raise SystemExit(main(Path(sys.argv[1]), Path(sys.argv[2])))
