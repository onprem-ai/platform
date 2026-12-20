"""Long answers start with a table of contents and are read one section at a time."""

from control_plane.text_sections import (
    LONG_ANSWER_CHARACTERS,
    TABLE_OF_CONTENTS_CHARACTERS,
    section_numbers,
    section_text,
    sections_of,
    table_of_contents,
)

_TEXT = (
    "Before the first heading.\n\n"
    "## First\n\nOne.\n\n"
    "```sh\n## not a heading, a comment in a code block\n```\n\n"
    "## Second ##\n\nTwo.\n"
)


def test_sections_are_level_two_headings_outside_code_blocks() -> None:
    sections = sections_of(_TEXT)

    assert [(section.number, section.title) for section in sections] == [
        (0, "intro"),
        (1, "First"),
        (2, "Second"),
    ]
    assert _TEXT[sections[1].start :].startswith("## First")
    assert section_text(_TEXT, 1).endswith("```")
    assert section_text(_TEXT, 2) == "## Second ##\n\nTwo."
    assert section_text(_TEXT, 3) is None
    assert section_numbers(_TEXT) == [0, 1, 2]


def test_a_text_without_an_introduction_starts_with_section_one() -> None:
    assert section_numbers("## Only\n\ntext") == [1]


def test_a_short_text_has_no_table_of_contents() -> None:
    assert table_of_contents(_TEXT) is None
    assert table_of_contents("x" * LONG_ANSWER_CHARACTERS) is None


def test_a_long_text_names_its_length_and_where_each_section_starts() -> None:
    text = _TEXT + "\n" + "word " * 400

    contents = table_of_contents(text)

    assert contents is not None
    assert contents.startswith(
        f"{len(text)} characters, 3 sections (## headings, @ = where each starts in the "
        "text); `section` (a number) reads one."
    )
    assert f"2 Second @{text.index('## Second')}" in contents


def test_many_long_titles_are_cropped_to_fit_the_first_500_characters() -> None:
    text = "".join(
        f"## Step {number}: a long title that says a great deal about the step\n\n{'x' * 200}\n\n"
        for number in range(1, 16)
    )

    contents = table_of_contents(text)

    assert contents is not None
    assert len(contents) <= TABLE_OF_CONTENTS_CHARACTERS
    assert "15 Step 15" in contents and "…" in contents
