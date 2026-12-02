#!/opt/ocr-checker/venv/bin/python
"""Score the page texts of an OCR full pass with the olmOCR-Bench checker.

The OCR load generator image carries this file, the checker's source at its pinned
release (``olmocr/bench``, Apache-2.0) and the benchmark's test definitions at the
commit the page set is rendered from. The load generator starts it once, after the full
pass of an ``ocr-pages`` workload, in the same job:

    score.py --answers <directory> --result <file> [--converter <file>]

``--answers`` holds what the load generator wrote: ``pages.txt``, every page of the
page set as the test definitions name it (``<category>/<name>.pdf``, one per line), and
one file per answered page, ``<category>/<name>_pg1_repeat1.md``, the name the checker's
own runner reads. A page with no file was not answered: every test of it fails.

Every test is the checker's own class and runs its own ``run``; the math tests render
formulas with KaTeX in headless Chromium, as the checker does. The score is computed as
the checker's runner computes it (``olmocr/bench/benchmark.py``):

- one group per test definition file (``arxiv_math``, ``tables``, ...), and the group
  ``baseline``: one baseline test for every page whose file defines none (the page has
  text, and the text does not repeat itself);
- a group's score is the share of its tests that pass;
- the score is the mean of the groups' scores.

The checker reads Markdown: formulas between ``$`` or ``$$``, tables as Markdown or HTML
tables, no page headers or footers. A model that answers in a format of its own (layout
HTML, formulas in tags) is scored on what the checker can read of it, which is little.
``--converter`` names a Python file of that model's deploy profile that defines

    def to_markdown(answer: str) -> str

It is called once for every answered page, and its answer replaces the page's text
before any test runs. A converter that cannot be loaded, or raises on a page, stops the
scoring with the page and the reason: a defect in it must show, never lower the score.

``--result`` receives one JSON object: ``score``, ``tests`` and ``groups`` (``name``,
``tests``, ``score``, sorted by name). ``--load-only`` loads every test and writes
nothing: loading a math test renders its reference formula, which the checker keeps in
its cache, so the image build runs it once and every later run starts with the cache.
"""

import argparse
import importlib.util
import json
import os
import sys
from concurrent.futures import ThreadPoolExecutor
from pathlib import Path

from olmocr.bench.tests import BaselineTest, BasePDFTest, load_tests

#: Where the image keeps the test definitions.
DEFAULT_TESTS_DIRECTORY = Path(__file__).resolve().parent / "tests"
#: The group of the baseline tests the runner adds, as the checker names it.
BASELINE_GROUP = "baseline"


def load_groups(tests_directory: Path) -> dict[str, list[BasePDFTest]]:
    """Every test definition file's tests, by the file's name without its suffix."""
    files = sorted(tests_directory.glob("*.jsonl"))
    if not files:
        raise SystemExit(f"{tests_directory} holds no test definition file (*.jsonl)")
    return {file.stem: load_tests(str(file)) for file in files}


def add_baseline_tests(groups: dict[str, list[BasePDFTest]], pages: list[str]) -> None:
    """One baseline test for every page whose test definitions hold none, as the
    checker's runner adds them."""
    with_baseline = {test.pdf for tests in groups.values() for test in tests if test.type == "baseline"}
    added = [
        BaselineTest(id=f"{page}_baseline", pdf=page, page=1, type="baseline")
        for page in pages
        if page not in with_baseline
    ]
    if added:
        groups.setdefault(BASELINE_GROUP, []).extend(added)


def convert_answers(answers_directory: Path, converter_file: Path) -> int:
    """Replace every answered page's text with the converter's Markdown of it; answers
    how many pages it converted."""
    spec = importlib.util.spec_from_file_location("ocr_answer_converter", converter_file)
    if spec is None or spec.loader is None:
        raise SystemExit(f"the converter {converter_file} is not a Python file that can be loaded")
    module = importlib.util.module_from_spec(spec)
    try:
        spec.loader.exec_module(module)
    except Exception as error:  # noqa: BLE001 - whatever the converter's own code raises is the reason
        raise SystemExit(f"the converter {converter_file} could not be loaded ({type(error).__name__}): {error}") from error
    to_markdown = getattr(module, "to_markdown", None)
    if not callable(to_markdown):
        raise SystemExit(f"the converter {converter_file} defines no function to_markdown(answer: str) -> str")
    converted = 0
    for path in sorted(answers_directory.rglob("*_repeat1.md")):
        page = path.relative_to(answers_directory)
        try:
            markdown = to_markdown(path.read_text(encoding="utf-8"))
        except Exception as error:  # noqa: BLE001 - whatever the converter's own code raises is the reason
            raise SystemExit(
                f"the converter {converter_file} failed on the answer {page} ({type(error).__name__}): {error}"
            ) from error
        if not isinstance(markdown, str):
            raise SystemExit(
                f"the converter {converter_file} answered {type(markdown).__name__} for the answer {page}, not a string"
            )
        path.write_text(markdown, encoding="utf-8")
        converted += 1
    return converted


def answer_of(answers_directory: Path, test: BasePDFTest) -> str | None:
    """The page text the test reads, or None when the page was not answered."""
    path = answers_directory / f"{os.path.splitext(test.pdf)[0]}_pg{test.page}_repeat1.md"
    try:
        return path.read_text(encoding="utf-8")
    except FileNotFoundError:
        return None


def passes(answers_directory: Path, test: BasePDFTest) -> bool:
    """Whether the test passes on its page's text. A page that was not answered, and a
    test that raises, do not pass: the runner counts both as failed."""
    text = answer_of(answers_directory, test)
    if text is None:
        return False
    try:
        passed, _explanation = test.run(text)
    except Exception:  # noqa: BLE001 - the checker's runner counts a test that raises as failed
        return False
    return bool(passed)


def score(groups: dict[str, list[BasePDFTest]], answers_directory: Path) -> dict[str, object]:
    results: list[dict[str, object]] = []
    rates: list[float] = []
    total = 0
    with ThreadPoolExecutor(max_workers=min(os.cpu_count() or 1, 64)) as executor:
        for name in sorted(groups):
            tests = groups[name]
            passed = sum(executor.map(lambda test: passes(answers_directory, test), tests))
            rates.append(passed / len(tests))
            total += len(tests)
            results.append({"name": name, "tests": len(tests), "score": round(passed / len(tests), 4)})
    return {"score": round(sum(rates) / len(rates), 4), "tests": total, "groups": results}


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__.split("\n\n")[0])
    parser.add_argument("--tests", type=Path, default=DEFAULT_TESTS_DIRECTORY, help="The test definition files (*.jsonl)")
    parser.add_argument("--answers", type=Path, help="The directory of pages.txt and the page texts")
    parser.add_argument("--result", type=Path, help="The file the result is written to, one JSON object")
    parser.add_argument(
        "--converter",
        type=Path,
        help="A Python file defining to_markdown(answer: str) -> str, applied to every answered page before it is scored",
    )
    parser.add_argument("--load-only", action="store_true", help="Load every test, write nothing, and exit")
    arguments = parser.parse_args()

    groups = load_groups(arguments.tests)
    if arguments.load_only:
        print(f"loaded {sum(len(tests) for tests in groups.values())} tests of {len(groups)} files", file=sys.stderr)
        return 0
    if arguments.answers is None or arguments.result is None:
        parser.error("--answers and --result are required unless --load-only is given")
    pages_file = arguments.answers / "pages.txt"
    try:
        pages = [line.strip() for line in pages_file.read_text(encoding="utf-8").splitlines() if line.strip()]
    except FileNotFoundError:
        raise SystemExit(f"{pages_file} is missing: the load generator writes every page of the page set there") from None
    untested = sorted({test.pdf for tests in groups.values() for test in tests} - set(pages))
    if untested:
        raise SystemExit(
            f"the test definitions name {len(untested)} pages the page set does not hold, such as {untested[0]}: "
            "the test definitions and the page set are of different versions of the benchmark"
        )
    if arguments.converter is not None:
        converted = convert_answers(arguments.answers, arguments.converter)
        print(f"converted {converted} page texts with {arguments.converter}", file=sys.stderr)
    add_baseline_tests(groups, pages)
    arguments.result.write_text(json.dumps(score(groups, arguments.answers)) + "\n", encoding="utf-8")
    return 0


if __name__ == "__main__":
    sys.exit(main())
