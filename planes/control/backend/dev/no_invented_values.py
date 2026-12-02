"""The no-invented-values gate: an AST check that blocks sentinel strings
used as defaults and fallbacks.

The pattern this catches (both caused real defects this session):

1. A dict ``.get()`` with a sentinel default:
   ``request.session.get("username", "unknown")``: the session never
   stored a username, so every read returned the invented default, and the
   audit trail recorded a real user id beside a fabricated name.

2. A function parameter with a sentinel default:
   ``def record(actor_username: str = "system")``: any caller that
   forgot the real name silently wrote the sentinel to the database.

Grep cannot tell these from legitimate uses (a Docker state honestly named
"unknown", an error message about an unknown condition), so the check walks
the AST and looks at exactly the two shapes that produce invented values:
a string-literal default on a parameter, and a string-literal default on a
``.get()`` call. Nothing else is flagged.

Usage: python dev/no_invented_values.py [paths...]: exits 1 with every
violation named, or 0 silently.
"""

import ast
import sys
from pathlib import Path

#: The sentinel strings: plausible-looking values that mean "no value" and
#: must be NULL instead. Adding one is a deliberate change to this list:
#: the point is that the list is short, reviewed, and every entry has a
#: defect behind it.
SENTINEL_STRINGS = frozenset({
    "unknown",
    "undefined",
    "unspecified",
    "not-set",
    "not_set",
    "n/a",
    "none",
    "null",
    # A username default of "system" was this session's other real defect
    # (a caller that forgot the real name silently wrote it to the
    # database). Legitimate "system" uses are comparisons and type
    # annotations, which this gate does not flag; only defaults.
    "system",
    # The string "None": the workaround of writing the WORD instead of
    # the value. The honest absent string is None (the value), never
    # "None" (four characters that look like a value).
    "None",
})

#: Documented exceptions: a (file, line, reason) entry for a default whose
#: sentinel string is genuinely correct for its field. Empty today; adding
#: an entry is a deliberate act with a reason, reviewed in the diff.
ALLOWED_EXCEPTIONS: dict[tuple[str, int], str] = {}

#: The files this check walks: production Python only. Tests construct
#: their own worlds; generated code is not ours to change.
DEFAULT_GLOBS = (
    "control_plane/*.py",
)


def _is_sentinel(node: ast.AST) -> str | None:
    """The sentinel string this node carries, or None if it carries none."""
    if isinstance(node, ast.Constant) and isinstance(node.value, str):
        if node.value.lower() in SENTINEL_STRINGS:
            return node.value
    return None


def check_file(path: Path) -> list[str]:
    """Every violation in one file, as human-readable lines."""
    violations: list[str] = []
    try:
        tree = ast.parse(path.read_text(encoding="utf-8"), filename=str(path))
    except SyntaxError:
        # Not this gate's job: the linter catches syntax errors first.
        return violations

    for node in ast.walk(tree):
        # Shape 1: a function parameter whose default is a sentinel string.
        if isinstance(node, (ast.FunctionDef, ast.AsyncFunctionDef)):
            for default in [*node.args.defaults, *node.args.kw_defaults]:
                if default is None:
                    continue
                sentinel = _is_sentinel(default)
                if sentinel is not None and (
                    str(path), default.lineno
                ) not in ALLOWED_EXCEPTIONS:
                    violations.append(
                        f"{path}:{default.lineno}: the parameter default "
                        f'"{sentinel}" in {node.name}() is an invented '
                        f"value: a placeholder string standing where a "
                        f"real value should be. THE FIX IS ONE OF THREE "
                        f"SHAPES, never a fourth word: (1) remove the "
                        f"default and make the parameter required, so "
                        f"forgetting it is a loud TypeError; (2) default "
                        f"to None (the value, not the string 'None'), "
                        f"with the parameter typed Optional[str]; (3) "
                        f"default to the empty string '' when the field "
                        f"is genuinely a string with nothing in it: the "
                        f"empty string is honest because it is visibly "
                        f"empty and cannot masquerade as a value. DO NOT "
                        f"replace this default with a different "
                        f"placeholder word: a new string is the same "
                        f"defect with a spelling this list has not met. "
                        f"(the no-invented-values rule, CLAUDE.md)"
                    )
        # Shape 2: a .get() call whose default is a sentinel string.
        if (
            isinstance(node, ast.Call)
            and isinstance(node.func, ast.Attribute)
            and node.func.attr == "get"
        ):
            for keyword in node.keywords:
                if keyword.arg == "default":
                    sentinel = _is_sentinel(keyword.value)
                    if sentinel is not None and (
                        str(path), keyword.value.lineno
                    ) not in ALLOWED_EXCEPTIONS:
                        violations.append(
                            f"{path}:{keyword.value.lineno}: the .get() "
                            f'default "{sentinel}" is an invented value: '
                            f"the key is absent, and a placeholder string "
                            f"standing in for absence is a fabricated "
                            f"fact. THE FIX IS ONE OF THREE SHAPES, never "
                            f"a fourth word: (1) default to None (the "
                            f"value, not the string 'None') when the "
                            f"reader can handle absence; (2) default to "
                            f"the empty string '' when the field is "
                            f"genuinely a string with nothing in it: the "
                            f"empty string is honest because it is "
                            f"visibly empty; (3) if the absent case "
                            f"genuinely needs its own category, that is a "
                            f"missing STATE in the model: add the state, "
                            f"do not alias absence to a word. DO NOT "
                            f"replace this default with a different "
                            f"placeholder word: a new string is the same "
                            f"defect with a spelling this list has not "
                            f"met. (the no-invented-values rule, CLAUDE.md)"
                        )
            # The positional form: .get(key, "sentinel")
            if len(node.args) >= 2:
                sentinel = _is_sentinel(node.args[1])
                if sentinel is not None and (
                    str(path), node.args[1].lineno
                ) not in ALLOWED_EXCEPTIONS:
                    violations.append(
                        f"{path}:{node.args[1].lineno}: the .get() default "
                        f'"{sentinel}" is an invented value: the key is '
                        f"absent, and a placeholder string standing in for "
                        f"absence is a fabricated fact. THE FIX IS ONE OF "
                        f"THREE SHAPES, never a fourth word: (1) default "
                        f"to None (the value, not the string 'None') when "
                        f"the reader can handle absence; (2) default to "
                        f"the empty string '' when the field is "
                        f"genuinely a string with nothing in it: the empty "
                        f"string is honest because it is visibly empty; "
                        f"(3) if the absent case genuinely needs its own "
                        f"category, that is a missing STATE in the model: "
                        f"add the state, do not alias absence to a word. "
                        f"DO NOT replace this default with a "
                        f"different placeholder word: a new string is "
                        f"the same defect with a spelling this list has "
                        f"not met. (the no-invented-values rule, CLAUDE.md)"
                    )
    return violations


def main(argv: list[str]) -> int:
    if len(argv) > 1:
        paths = [Path(a) for a in argv[1:]]
    else:
        paths = []
        for pattern in DEFAULT_GLOBS:
            paths.extend(sorted(Path(".").glob(pattern)))

    violations: list[str] = []
    for path in paths:
        if path.is_file():
            violations.extend(check_file(path))

    if violations:
        print(
            f"The no-invented-values gate found {len(violations)} "
            "violation(s):",
            file=sys.stderr,
        )
        for violation in violations:
            print(f"  {violation}", file=sys.stderr)
        print(
            "\nWhen there is no real value, the field is NULL (or the "
            "parameter is required): never an invented placeholder. See "
            "CLAUDE.md (no invented values).",
            file=sys.stderr,
        )
        return 1
    return 0


if __name__ == "__main__":
    raise SystemExit(main(sys.argv))
