"""Build the prompt set the coding workloads read, from pinned public datasets.

A person runs this once and publishes its output as the OnPrem AI model storage
repository ``onprem-ai--coding-prompts--v1``; it never runs on an inference node or in a
release build. The workloads are in WORKLOADS.md ("Coding workloads").

The set holds 10,000 real prompts, each one user message of a chat completion:

- ``edit-file`` (4,000): a real GitHub commit from CommitPackFT (bigcode/commitpackft),
  the file before the commit, then the commit's subject as the instruction, then "Output
  the complete updated file only". The answer copies most of its input. Only repositories
  under a permissive license (MIT, Apache-2.0, BSD, ISC, CC0, Unlicense), files of 1,200
  to 12,000 characters after the commit, at most 12,000 before it and at most twice as
  long after it as before. CommitPackFT's files are short: the chosen ones are 1,400
  characters long at the median.
- ``write-code`` (4,000): the first message of a real conversation from WildChat-4.8M
  (allenai/WildChat-4.8M) whose first answer held code, with no code in the message.
- ``discuss-code`` (2,000): the same, where the message holds code (explain, fix, review).

WildChat messages are English, from conversations flagged neither toxic nor redacted, and
their first answer was 1,000 to 7,000 characters long: about 300 to 2,000 tokens. A prompt
that looks like it carries a secret (an API key, a private key, a password assignment) or
an e-mail address outside example domains is dropped, never edited. Duplicates (the same
file before a commit; the same start of a message) are kept once. Prompts are drawn with
seed 1 from candidates sorted by their source id, so a second build gives the same bytes.

The output holds ``prompts.jsonl`` (one JSON object per line, ordered by ``id``),
``ATTRIBUTION.txt`` (the sources and their licenses), and ``SHA256SUMS`` listing both. The
script prints the sha256 of ``SHA256SUMS``.

Usage, from this directory (the downloads, about 2 GB, are kept in the first directory
and checked against the sha256 pinned below):

    uv run --frozen python build.py <download directory> <output directory>
"""

import hashlib
import json
import random
import re
import sys
import urllib.parse
import urllib.request
from collections import Counter
from pathlib import Path
from typing import Any

import pyarrow.parquet as pq

COMMITPACKFT_REVISION = "fc56fe33c030c6daa414c2b112c932b8eed085e6"
WILDCHAT_REVISION = "c827c6df8fcf008219ffaffa4d1dd77491099367"
SEED = 1

#: Edit prompts per programming language: CommitPackFT's directory name, and how many.
EDIT_QUOTAS: dict[str, int] = {
    "python": 900,
    "javascript": 550,
    "typescript": 400,
    "java": 400,
    "go": 200,
    "c++": 300,
    "c#": 250,
    "c": 200,
    "rust": 200,
    "php": 200,
    "ruby": 150,
    "shell": 100,
    "kotlin": 50,
    "swift": 50,
    "scala": 50,
}
WRITE_CODE_PROMPTS = 4000
DISCUSS_CODE_PROMPTS = 2000
#: WildChat shards read: every tenth of the 86, spread over the collection period.
WILDCHAT_SHARDS = ("00000", "00010", "00020", "00030", "00040", "00050", "00060", "00070", "00080")

#: The sha256 of every downloaded file, so a build reads the bytes this one did.
DOWNLOAD_SHA256: dict[str, str] = {
    "commitpackft-c#.jsonl": "a58a0a03a9965fae11e20c53cf5661ecca6ae5b3ca241f2989db4c2c1be5c04a",
    "commitpackft-c++.jsonl": "ee59eb0dca07dadb74bde829134e0d3c42176e198773f125a14554a5547df4f2",
    "commitpackft-c.jsonl": "a67d9aeac62e693fb782030ad7c4aa9e0d9f38a02bd2e06a438604a92628ca71",
    "commitpackft-go.jsonl": "05a65e973fcc6894a234fb382987cc25e26f053d60b032ea83540a5b36a528b8",
    "commitpackft-java.jsonl": "c51a331320f4220d6053e3389485916c738fcaccfd583298b7738af834fa19b9",
    "commitpackft-javascript.jsonl": "968688a1163c2dbbced0d0f9cf1dd52bc0b626c2ad9b02ff23f5700b2e277f25",
    "commitpackft-kotlin.jsonl": "7d50dc25bc6ab0d306cb8b361ae6c216b575ec221fbe324aa9dd54459b711210",
    "commitpackft-php.jsonl": "fda88bbb6483a504dcbaec36abd363eb6ae99531431fecc924d95ecdad91c691",
    "commitpackft-python.jsonl": "d167da37e1058371c48e057cd8815d03700c867dd8bcf58e61420d4dcd288d73",
    "commitpackft-ruby.jsonl": "6b1970e1c286f98445e519b92360eac5618f29f422c56ac949623d42dccd04b1",
    "commitpackft-rust.jsonl": "5611f3701026acf3c43ba64da50f4f65a078e84fba56e2bf313e8f2996b0cc68",
    "commitpackft-scala.jsonl": "76adbfb79a03842593fc2533b82ef3e58924d7c390838cd00964ba5a613aeee3",
    "commitpackft-shell.jsonl": "08eef5271d29368db2af8b0ca127c8d249d056ae7f6bce9c0692ade5dcad66ca",
    "commitpackft-swift.jsonl": "ae35963fd304fb7fd83f4dea9eca5e61965ca5d4787db6200e82ce0d24d34358",
    "commitpackft-typescript.jsonl": "43d32596844c62aa23b0e5a8811648f6f20fa07d9ab80499d66507136b844a76",
    "wildchat-00000.parquet": "6df660dca78dd92b865bef09b928992ceb6c913b4f06082315876a5997ad2eaa",
    "wildchat-00010.parquet": "5c0ae4433886ec1ea0dc4f7daa1f26574e75c471614b6d2420afd674a338f153",
    "wildchat-00020.parquet": "eef65cc1403a4528857b4caa310cf962bf459c11a2e961333507afcc5c2a922f",
    "wildchat-00030.parquet": "d12254a456e9e17f1b8f9c62203d8951e18edcfcf491135043842c5de618f679",
    "wildchat-00040.parquet": "f41233bedd45025533b06ad929697b1254645bcea92b8fffa2d36787aabcbea0",
    "wildchat-00050.parquet": "203f57614c093871cbe42dd9da0528cb33354230a511d3ec509c80c6fce0b116",
    "wildchat-00060.parquet": "be5810990246339f316addbeb9d27a4a60281fc82e11fa5781a56c3ec0f2ec85",
    "wildchat-00070.parquet": "456dcd23a5440b3ff11e9929fe0b3f2df980722520f0cf10ac4c97b3e0e0840c",
    "wildchat-00080.parquet": "1ed63ac322419a05307a474c0db595cb440ca8d72c434dfcfd74f4bdf90028ae",
}

PERMISSIVE_LICENSES = frozenset({"mit", "apache-2.0", "bsd-3-clause", "bsd-2-clause", "isc", "cc0-1.0", "unlicense"})
EDIT_FILE_CHARACTERS = (1_200, 12_000)
ANSWER_CHARACTERS = (1_000, 7_000)
WRITE_PROMPT_CHARACTERS = (20, 6_000)
DISCUSS_PROMPT_CHARACTERS = (200, 12_000)
EDIT_INSTRUCTION = "Output the complete updated file only, without explanation."

SECRET_PATTERNS = [
    re.compile(pattern)
    for pattern in (
        r"sk-[A-Za-z0-9_-]{20,}",
        r"AKIA[0-9A-Z]{16}",
        r"gh[pousr]_[A-Za-z0-9]{30,}",
        r"github_pat_[A-Za-z0-9_]{20,}",
        r"xox[abprs]-[A-Za-z0-9-]{10,}",
        r"AIza[0-9A-Za-z_-]{35}",
        r"-----BEGIN [A-Z ]*PRIVATE KEY-----",
        r"eyJ[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}",
        r"(?i)\b(password|passwd|secret|api[_-]?key|access[_-]?token|auth[_-]?token)\b\s*[:=]\s*['\"][^'\"\s]{8,}['\"]",
    )
]
EMAIL = re.compile(r"[A-Za-z0-9._%+-]+@([A-Za-z0-9-]+(?:\.[A-Za-z0-9-]+)+)")
EXAMPLE_DOMAINS = re.compile(r"(^|\.)(example\.(com|org|net)|localhost|test|invalid)$", re.IGNORECASE)
CODE_LINE = re.compile(
    r"[;{}]\s*$|^\s*(def|class|import|from|function|const|let|var|public|private|return|#include|SELECT|for|if|while)\b"
)
FENCE_LANGUAGE = re.compile(r"```\s*([A-Za-z0-9+#_.-]+)")
LANGUAGE_ALIASES = {
    "py": "python", "python3": "python", "js": "javascript", "jsx": "javascript", "ts": "typescript",
    "tsx": "typescript", "sh": "shell", "bash": "shell", "zsh": "shell", "cpp": "c++", "cc": "c++",
    "cs": "c#", "csharp": "c#", "golang": "go", "rs": "rust", "rb": "ruby", "kt": "kotlin",
}


def download(directory: Path, name: str, url: str) -> Path:
    """The file at url, downloaded once into directory and checked against its pin."""
    path = directory / name
    if not path.exists():
        print(f"downloading {url}", file=sys.stderr)
        partial = path.with_suffix(path.suffix + ".partial")
        with urllib.request.urlopen(url) as response, partial.open("wb") as output:  # noqa: S310 - pinned https URLs
            while chunk := response.read(1 << 20):
                output.write(chunk)
        partial.rename(path)
    digest = hashlib.sha256(path.read_bytes()).hexdigest()
    pinned = DOWNLOAD_SHA256[name]
    if digest != pinned:
        raise SystemExit(
            f"{path} has sha256 {digest}; this build reads the file with sha256 {pinned}. "
            "Delete the file to download it again."
        )
    return path


def unsafe(text: str) -> bool:
    """Whether text looks like it carries a secret or a person's e-mail address."""
    if any(pattern.search(text) for pattern in SECRET_PATTERNS):
        return True
    return any(not EXAMPLE_DOMAINS.search(match.group(1)) for match in EMAIL.finditer(text))


def normalized(text: str) -> str:
    return " ".join(text.lower().split())


def fingerprint(text: str) -> str:
    return hashlib.sha256(normalized(text).encode("utf-8")).hexdigest()


def holds_code(text: str) -> bool:
    """Whether a message pastes code: a fenced block, or at least six lines that read as code."""
    if "```" in text:
        return True
    return sum(1 for line in text.splitlines() if CODE_LINE.search(line)) >= 6


def answer_language(answer: str) -> str | None:
    """The language of the answer's first fenced block, when it names one."""
    match = FENCE_LANGUAGE.search(answer)
    if match is None:
        return None
    language = match.group(1).lower()
    return LANGUAGE_ALIASES.get(language, language)


def edit_candidates(directory: Path, language: str) -> list[dict[str, Any]]:
    """CommitPackFT commits of one language that make an edit prompt, one per file before
    the commit, sorted by source id."""
    path_segment = urllib.parse.quote(language, safe="")
    path = download(
        directory,
        f"commitpackft-{language}.jsonl",
        f"https://huggingface.co/datasets/bigcode/commitpackft/resolve/{COMMITPACKFT_REVISION}/data/{path_segment}/data.jsonl",
    )
    candidates: dict[str, dict[str, Any]] = {}
    with path.open(encoding="utf-8") as lines:
        for line in lines:
            record = json.loads(line)
            old, new, subject = record["old_contents"], record["new_contents"], record["subject"].strip()
            if record["license"] not in PERMISSIVE_LICENSES or len(subject) < 10:
                continue
            if not EDIT_FILE_CHARACTERS[0] <= len(new) <= EDIT_FILE_CHARACTERS[1]:
                continue
            if old == new or len(old) * 2 < len(new) or len(old) > EDIT_FILE_CHARACTERS[1]:
                continue
            if unsafe(old) or unsafe(new) or unsafe(subject):
                continue
            prompt = (
                f"Here is the file `{record['new_file']}`:\n\n```\n{old.rstrip()}\n```\n\n"
                f"{subject}\n\n{EDIT_INSTRUCTION}"
            )
            key = fingerprint(old)
            source_id = f"{record['commit']}:{record['new_file']}"
            if key in candidates and candidates[key]["source_id"] <= source_id:
                continue
            candidates[key] = {
                "kind": "edit-file",
                "programming_language": language,
                "source": "bigcode/commitpackft",
                "source_id": source_id,
                "source_license": record["license"],
                "source_repositories": record["repos"],
                "prompt": prompt,
            }
    return sorted(candidates.values(), key=lambda candidate: candidate["source_id"])


def conversation_candidates(directory: Path) -> tuple[list[dict[str, Any]], list[dict[str, Any]]]:
    """WildChat first messages that make a write-code or a discuss-code prompt, sorted by
    source id."""
    write: dict[str, dict[str, Any]] = {}
    discuss: dict[str, dict[str, Any]] = {}
    for shard in WILDCHAT_SHARDS:
        path = download(
            directory,
            f"wildchat-{shard}.parquet",
            f"https://huggingface.co/datasets/allenai/WildChat-4.8M/resolve/{WILDCHAT_REVISION}/data/train-{shard}-of-00086.parquet",
        )
        table = pq.read_table(path, columns=["conversation_hash", "conversation", "language", "toxic", "redacted"])
        for row in table.to_pylist():
            if row["language"] != "English" or row["toxic"] or row["redacted"]:
                continue
            turns = row["conversation"]
            if len(turns) < 2 or turns[0]["role"] != "user" or turns[1]["role"] != "assistant":
                continue
            message, answer = (turns[0]["content"] or "").strip(), turns[1]["content"] or ""
            if "```" not in answer or not ANSWER_CHARACTERS[0] <= len(answer) <= ANSWER_CHARACTERS[1]:
                continue
            discusses = holds_code(message)
            low, high = DISCUSS_PROMPT_CHARACTERS if discusses else WRITE_PROMPT_CHARACTERS
            if not low <= len(message) <= high or unsafe(message):
                continue
            target = discuss if discusses else write
            key = fingerprint(message[:400])
            source_id = row["conversation_hash"]
            if key in target and target[key]["source_id"] <= source_id:
                continue
            target[key] = {
                "kind": "discuss-code" if discusses else "write-code",
                "programming_language": answer_language(answer),
                "source": "allenai/WildChat-4.8M",
                "source_id": source_id,
                "source_license": "odc-by",
                "source_repositories": None,
                "prompt": message,
            }
    by_id = lambda candidate: candidate["source_id"]  # noqa: E731
    return sorted(write.values(), key=by_id), sorted(discuss.values(), key=by_id)


def draw(candidates: list[dict[str, Any]], count: int, what: str, shuffle: random.Random) -> list[dict[str, Any]]:
    if len(candidates) < count:
        raise SystemExit(f"{what}: {len(candidates)} candidates, and the set takes {count}")
    return shuffle.sample(candidates, count)


ATTRIBUTION = f"""Coding prompt set

The prompts in prompts.jsonl come from two public datasets. Every prompt names
its source, its id there and its license (fields source, source_id,
source_license, source_repositories).

edit-file prompts: CommitPackFT (https://huggingface.co/datasets/bigcode/commitpackft),
revision {COMMITPACKFT_REVISION}, by the BigCode project. Each prompt holds one
file of a GitHub repository before one commit, and that commit's subject. The
file is the repository's own work under the license named in source_license
(only MIT, Apache-2.0, BSD-2-Clause, BSD-3-Clause, ISC, CC0-1.0 and Unlicense
repositories were taken); source_repositories names the repositories it was
found in. CommitPackFT is distributed under the MIT License.

write-code and discuss-code prompts: WildChat-4.8M
(https://huggingface.co/datasets/allenai/WildChat-4.8M), revision
{WILDCHAT_REVISION}, by the Allen Institute for AI. Each prompt is the first
message of a conversation, as its user wrote it. Contains information from
WildChat-4.8M, which is made available under the ODC Attribution License
(https://opendatacommons.org/licenses/by/1-0/).

Selection: the build script planes/inference/load-generator/coding-prompts/build.py
of the OnPrem AI platform repository, seed {SEED}.
"""


def main(downloads: Path, destination: Path) -> int:
    if destination.exists() and any(destination.iterdir()):
        print(f"{destination} is not empty; build into an empty directory", file=sys.stderr)
        return 1
    downloads.mkdir(parents=True, exist_ok=True)
    shuffle = random.Random(SEED)  # noqa: S311 - a fixed, documented selection, never a secret
    chosen: list[dict[str, Any]] = []
    for language, count in EDIT_QUOTAS.items():
        chosen += draw(edit_candidates(downloads, language), count, f"edit-file {language}", shuffle)
    write, discuss = conversation_candidates(downloads)
    chosen += draw(write, WRITE_CODE_PROMPTS, "write-code", shuffle)
    chosen += draw(discuss, DISCUSS_CODE_PROMPTS, "discuss-code", shuffle)
    chosen.sort(key=lambda prompt: (prompt["kind"], prompt["source"], prompt["source_id"]))
    destination.mkdir(parents=True, exist_ok=True)
    lines = []
    for index, prompt in enumerate(chosen, start=1):
        lines.append(json.dumps({"id": f"coding-{index:05d}", **prompt}, ensure_ascii=False, sort_keys=True) + "\n")
    prompts = "".join(lines).encode("utf-8")
    attribution = ATTRIBUTION.encode("utf-8")
    (destination / "prompts.jsonl").write_bytes(prompts)
    (destination / "ATTRIBUTION.txt").write_bytes(attribution)
    sums = "".join(
        f"{hashlib.sha256(content).hexdigest()}  {name}\n"
        for name, content in sorted({"ATTRIBUTION.txt": attribution, "prompts.jsonl": prompts}.items())
    )
    (destination / "SHA256SUMS").write_text(sums, encoding="utf-8")
    kinds = Counter(prompt["kind"] for prompt in chosen)
    print(f"{len(chosen)} prompts {dict(kinds)}, {len(prompts) / 1e6:.1f} MB", file=sys.stderr)
    print(hashlib.sha256(sums.encode("utf-8")).hexdigest())
    return 0


if __name__ == "__main__":
    if len(sys.argv) != 3:
        print(__doc__, file=sys.stderr)
        sys.exit(2)
    sys.exit(main(Path(sys.argv[1]), Path(sys.argv[2])))
