"""Compares an agent's answer with the facts the platform gave.

An answer is ``right`` when it holds every fact, ``wrong`` when one is missing, and
``read`` when it holds every fact and also names something that does not belong: an agent
may name a thing to say why it left it out, which only a person can tell.
"""

import re
from collections.abc import Sequence
from dataclasses import dataclass, field

_UNITS = {
    "k": 1e3, "thousand": 1e3, "m": 1e6, "million": 1e6, "b": 1e9, "billion": 1e9,
    "kb": 1e3, "mb": 1e6, "gb": 1e9, "tb": 1e12,
    "kib": 2**10, "mib": 2**20, "gib": 2**30, "tib": 2**40,
    "kwh": 1e3, "wh": 1, "kw": 1e3, "w": 1,
}  # fmt: skip
_WORDS = ["zero", "one", "two", "three", "four", "five", "six", "seven", "eight", "nine", "ten", "eleven", "twelve"]
_TIMES = {"once": 1.0, "twice": 2.0}
_NUMBER = re.compile(r"(?<![\w.])(\d+(?:\.\d+)?)(?:\s*([A-Za-z]+))?")


@dataclass(frozen=True)
class Names:
    """Every one of ``wanted``, and none of ``others``. A name also counts by its last
    path segment when that is unique, and an id by its first 8 characters."""

    wanted: list[str]
    others: list[str] = field(default_factory=list)


@dataclass(frozen=True)
class Number:
    """A number within ``low`` to ``high``, in any unit an answer may use."""

    what: str
    low: float
    high: float


@dataclass(frozen=True)
class Text:
    """One of several ways to write a fact, such as a time. With a phrase of ``none_of``, which may
    deny it, a person decides."""

    what: str
    any_of: list[str]
    none_of: list[str] = field(default_factory=list)


Fact = Names | Number | Text


def about(what: str, value: float, tolerance: float = 0.01) -> Number:
    """A number that may be rounded: within ``tolerance`` of ``value``."""
    return Number(what, value - abs(value) * tolerance, value + abs(value) * tolerance)


def spanning(before: Sequence[Fact], after: Sequence[Fact]) -> list[Fact]:
    """The facts read after a run, each number widened to what it was before: a live figure
    moves while the agent works."""
    was = {fact.what: fact for fact in before if isinstance(fact, Number)}
    return [
        Number(fact.what, min(fact.low, was[fact.what].low), max(fact.high, was[fact.what].high))
        if isinstance(fact, Number) and fact.what in was
        else fact
        for fact in after
    ]


def numbers_in(answer: str) -> set[float]:
    """Every number an answer holds, as written and scaled by the unit behind it."""
    joined = re.sub(r"(?<=\d)[,'’\u00a0\u202f\u2009](?=\d{3}(?!\d))", "", answer)
    # "0.6 of 95.6 GiB" gives its unit once.
    joined = re.sub(r"(\d) ?(?:of|/) ?(\d+(?:\.\d+)?) ?([A-Za-z]+)", r"\1 \3 of \2 \3", joined)
    found: set[float] = set()
    for digits, unit in _NUMBER.findall(joined):
        found.add(float(digits))
        if unit.lower() in _UNITS:
            found.add(float(digits) * _UNITS[unit.lower()])
    for value, word in enumerate(_WORDS):
        if re.search(rf"\b{word}\b", answer, re.IGNORECASE):
            found.add(float(value))
    found |= {value for word, value in _TIMES.items() if re.search(rf"(?i)\b{word}\b", answer)}
    return found


def _is_id(name: str) -> bool:
    return re.fullmatch(r"[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}", name) is not None


def _named(name: str, among: list[str], answer: str) -> bool:
    if _is_id(name):
        # Ids made in the same moment share their first characters: then only the whole counts.
        short = name[:8]
        unique = sum(other.startswith(short) for other in among) == 1
        return (short if unique else name) in answer
    last = name.rsplit("/", 1)[-1]
    spellings = [name]
    if sum(other.rsplit("/", 1)[-1] == last for other in among) == 1:
        spellings.append(last)
    # A longer name that contains this one does not name it.
    return any(re.search(rf"(?<![\w.-]){re.escape(s)}(?![\w-])(?!\.\w)", answer) for s in spellings)


def grade(answer: str, facts: Sequence[Fact]) -> tuple[str, list[str]]:
    """``right``, ``wrong`` or ``read``, with the reasons."""
    missing: list[str] = []
    extra: list[str] = []
    numbers = numbers_in(answer)
    for fact in facts:
        match fact:
            case Names(wanted, others):
                among = [*wanted, *others]
                missing += [f"does not name {n}" for n in wanted if not _named(n, among, answer)]
                extra += [f"also names {n}" for n in others if _named(n, among, answer)]
            case Number(what, low, high):
                if not any(low <= number <= high for number in numbers):
                    wanted_number = f"{low:g}" if low == high else f"{low:g} to {high:g}"
                    missing.append(f"{what}: no number is {wanted_number}")
            case Text(what, any_of, none_of):
                if not any(text.lower() in answer.lower() for text in any_of):
                    missing.append(f"{what}: none of {any_of}")
                extra += [f"{what}: also says {t}" for t in none_of if t.lower() in answer.lower()]
    if missing:
        return "wrong", missing + extra
    return ("read", extra) if extra else ("right", [])
