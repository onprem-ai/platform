"""Long answers an agent reads, with a table of contents first and one section at a time.

Agents that read an answer of unknown length often look at its first 1500 characters
only (``| head -c 1500``). An answer longer than that -- a skill, a guide, a
``describe_operation`` answer -- starts with its length and a table of contents that
fits into its first 500 characters, so an agent that cuts it knows what it missed, and
each section can be read on its own (issue #60, B1).

A section is a level-2 markdown heading (``## ...``) and the text up to the next one;
the text before the first heading is section 0. Headings inside a fenced code block are
text, not sections.
"""

import re

from pydantic import BaseModel, ConfigDict

#: An answer longer than this starts with a table of contents.
LONG_ANSWER_CHARACTERS = 1500

#: The most characters of a table of contents: within the first 500 characters of the
#: answer, with room for the JSON around it.
TABLE_OF_CONTENTS_CHARACTERS = 440

#: The fewest characters a section's title keeps when titles are cropped to fit.
_MINIMUM_TITLE_CHARACTERS = 8

_HEADING = re.compile(r"^## +(.+?)\s*#*\s*$")
_FENCE = re.compile(r"^\s*(```|~~~)")


class Section(BaseModel):
    """One section: its number, its title, and where it stands in the text."""

    model_config = ConfigDict(extra="forbid", strict=True, frozen=True)

    number: int
    title: str
    start: int
    end: int


def sections_of(markdown: str) -> list[Section]:
    """The text's sections in order; section 0, the text before the first heading, only
    when it holds more than white space."""
    starts: list[tuple[int, str]] = []
    in_fence = False
    position = 0
    for line in markdown.splitlines(keepends=True):
        if _FENCE.match(line):
            in_fence = not in_fence
        elif not in_fence and (heading := _HEADING.match(line.rstrip("\r\n"))):
            starts.append((position, heading.group(1)))
        position += len(line)
    sections: list[Section] = []
    first = starts[0][0] if starts else len(markdown)
    if markdown[:first].strip():
        sections.append(Section(number=0, title="intro", start=0, end=first))
    for index, (start, title) in enumerate(starts):
        end = starts[index + 1][0] if index + 1 < len(starts) else len(markdown)
        sections.append(Section(number=index + 1, title=title, start=start, end=end))
    return sections


def _cropped(title: str, limit: int) -> str:
    return title if len(title) <= limit else title[: max(limit - 1, 1)].rstrip() + "…"


def table_of_contents(markdown: str, *, argument: str = "section") -> str | None:
    """The text's length and its sections, each with its number and the character it
    starts at, in at most ``TABLE_OF_CONTENTS_CHARACTERS``; None for a text that is not
    longer than ``LONG_ANSWER_CHARACTERS``. ``argument`` names the argument that reads
    one section."""
    if len(markdown) <= LONG_ANSWER_CHARACTERS:
        return None
    sections = sections_of(markdown)
    head = (
        f"{len(markdown)} characters, {len(sections)} sections (## headings, @ = where each "
        f"starts in the text); `{argument}` (a number) reads one. "
    )
    if not sections:
        return head.strip()
    longest = max(len(section.title) for section in sections)
    while True:
        entries = "; ".join(
            f"{section.number} {_cropped(section.title, longest)} @{section.start}"
            for section in sections
        )
        text = head + entries
        if len(text) <= TABLE_OF_CONTENTS_CHARACTERS or longest <= _MINIMUM_TITLE_CHARACTERS:
            return text[:TABLE_OF_CONTENTS_CHARACTERS]
        longest -= 1


def section_text(markdown: str, number: int) -> str | None:
    """One section's text, its heading included; None when the text has no section with
    this number."""
    for section in sections_of(markdown):
        if section.number == number:
            return markdown[section.start : section.end].strip()
    return None


def section_numbers(markdown: str) -> list[int]:
    """The numbers of the text's sections, for an answer that names the ones there are."""
    return [section.number for section in sections_of(markdown)]
