"""The typed-query-results gate: an AST check that every SQL result is read
through a typed accessor, never as a bare SQLAlchemy ``Row``.

The defect this catches: SQLAlchemy types ``Row.__getattr__`` as
``(str) -> Any``, so ``row.any_name`` on the row of a column-list select
type-checks whatever the name is. A column the select never named, or a typo,
fails only at runtime. The smoke test read ``row.deploy_profile_digest`` from
a select that did not name the column; the AttributeError was swallowed per
service, every deployed model was skipped on every cycle for two weeks, and
the Status page showed no uptime bars. Pyright could not see it, and a stub
cannot fix ``Row`` (SQLAlchemy imports it relatively, past any stub), so the
rule is enforced here instead.

The rule: the result of ``<session>.execute(statement)`` is read through one of
the accessors that carry the select's types --

- ``.scalars()`` / ``.scalar()`` / ``.scalar_one()`` / ``.scalar_one_or_none()``:
  one column, or a mapped class (``select(Model)``, typed attributes);
- ``.tuples()`` / ``.t``: rows as ``tuple[...]`` of the selected columns'
  types, read by position (``for name, size in result.tuples()``), where a
  by-name read is a pyright error;
- ``.rowcount`` / ``.inserted_primary_key``: a write's outcome;

or not read at all. An insert, update or delete without ``.returning(...)``
carries no rows and is not checked (its rowcount may be read any way). A
result assigned to a name passes when every later read of that name in the
same function is one of those accessors. Anything else -- ``.all()``,
``.first()``, ``.one()``, ``.mappings()``, iteration, indexing -- hands out a
bare ``Row`` and is a violation.

Only calls with at least one argument are checked: a Redis pipeline's
``execute()`` takes none and is not a SQL result.

Usage: python dev/typed_query_results.py [paths...]: exits 1 with every
violation named, or 0 silently.
"""

import ast
import sys
from pathlib import Path

#: The accessors that carry the select's types (or read a write's outcome).
TYPED_ACCESSORS = frozenset({
    "scalars",
    "scalar",
    "scalar_one",
    "scalar_one_or_none",
    "tuples",
    "t",
    "rowcount",
    "inserted_primary_key",
})

#: Steps that keep the result's shape and may come before a typed accessor
#: (``result.unique().scalars()``).
PASS_THROUGH = frozenset({"unique"})

#: The files this check walks: production Python only, every package.
DEFAULT_GLOBS = ("control_plane/**/*.py",)


def _parents(tree: ast.AST) -> dict[ast.AST, ast.AST]:
    parents: dict[ast.AST, ast.AST] = {}
    for node in ast.walk(tree):
        for child in ast.iter_child_nodes(node):
            parents[child] = node
    return parents


def _first_read(node: ast.AST, parents: dict[ast.AST, ast.AST]) -> tuple[str | None, ast.AST]:
    """The first accessor read from ``node`` after pass-through steps, and the
    outermost node of the expression so far. None when nothing is read off it."""
    current = node
    parent = parents.get(current)
    while isinstance(parent, ast.Attribute):
        if parent.attr not in PASS_THROUGH:
            return parent.attr, parent
        call = parents.get(parent)
        current = call if isinstance(call, ast.Call) and call.func is parent else parent
        parent = parents.get(current)
    return None, current


def _enclosing_function(node: ast.AST, parents: dict[ast.AST, ast.AST]) -> ast.AST | None:
    current = parents.get(node)
    while current is not None and not isinstance(
        current, (ast.FunctionDef, ast.AsyncFunctionDef, ast.Module)
    ):
        current = parents.get(current)
    return current


def _assigned_name_reads_are_typed(
    name: str, assignment: ast.AST, parents: dict[ast.AST, ast.AST]
) -> bool:
    scope = _enclosing_function(assignment, parents)
    if scope is None:
        return False
    for node in ast.walk(scope):
        if isinstance(node, ast.Name) and node.id == name and isinstance(node.ctx, ast.Load):
            accessor, _ = _first_read(node, parents)
            if accessor not in TYPED_ACCESSORS:
                return False
    return True


#: The statement builders of a write: their result carries no rows unless the
#: statement adds ``.returning(...)``.
WRITE_BUILDERS = ("insert", "update", "delete")


def _builder_root(statement: ast.AST) -> tuple[str | None, bool]:
    """The statement's builder chain: the name it starts from (``update``,
    ``sa.delete``'s ``delete``, or a local variable's name), and whether the
    chain adds ``.returning(...)``."""
    current = statement
    returning = False
    while True:
        if isinstance(current, ast.Call):
            current = current.func
        elif isinstance(current, ast.Attribute):
            if current.attr == "returning":
                returning = True
            if not isinstance(current.value, (ast.Call, ast.Attribute, ast.Name)):
                return None, returning
            if isinstance(current.value, ast.Name) and current.attr.endswith(WRITE_BUILDERS):
                return current.attr, returning  # sa.update(...), postgresql.insert(...)
            current = current.value
        elif isinstance(current, ast.Name):
            return current.id, returning
        else:
            return None, returning


def _is_write(statement: ast.AST, scope: ast.AST | None, parents: dict[ast.AST, ast.AST]) -> bool:
    """Whether a statement is an insert, update or delete without ``.returning``:
    followed through its builder chain, and through every assignment of the
    local name it was built in (``statement = insert(...)`` then
    ``statement = statement.on_conflict_do_nothing(...)``)."""
    root, returning = _builder_root(statement)
    if root is None or returning:
        return False
    if root.endswith(WRITE_BUILDERS):
        return True
    if scope is None:
        return False
    assigned = [
        node.value
        for node in ast.walk(scope)
        if isinstance(node, ast.Assign)
        and len(node.targets) == 1
        and isinstance(node.targets[0], ast.Name)
        and node.targets[0].id == root
    ]
    if not assigned:
        return False
    for value in assigned:
        value_root, value_returning = _builder_root(value)
        if value_returning:
            return False
        if value_root == root:
            continue  # a step on the same statement: statement = statement.where(...)
        if value_root is None or not value_root.endswith(WRITE_BUILDERS):
            return False
    return True


def check_file(path: Path) -> list[str]:
    """Every violation in one file, as human-readable lines."""
    try:
        tree = ast.parse(path.read_text(encoding="utf-8"), filename=str(path))
    except SyntaxError:
        # Not this gate's job: the linter catches syntax errors first.
        return []
    parents = _parents(tree)
    violations: list[str] = []
    for node in ast.walk(tree):
        if not (
            isinstance(node, ast.Call)
            and isinstance(node.func, ast.Attribute)
            and node.func.attr == "execute"
            and (node.args or node.keywords)
        ):
            continue
        statement = node.args[0] if node.args else node.keywords[0].value
        if _is_write(statement, _enclosing_function(node, parents), parents):
            continue  # no rows to read; rowcount is the outcome
        result: ast.AST = node
        if isinstance(parents.get(result), ast.Await):
            result = parents[result]
        accessor, outermost = _first_read(result, parents)
        if accessor in TYPED_ACCESSORS:
            continue
        holder = parents.get(outermost)
        if accessor is None and isinstance(holder, ast.Expr):
            continue  # a write whose result is not read
        if (
            accessor is None
            and isinstance(holder, (ast.Assign, ast.AnnAssign))
            and len(targets := getattr(holder, "targets", [getattr(holder, "target", None)])) == 1
            and isinstance(targets[0], ast.Name)
            and _assigned_name_reads_are_typed(targets[0].id, holder, parents)
        ):
            continue
        read = f".{accessor}" if accessor else "the result as a whole"
        violations.append(
            f"{path}:{node.lineno}: execute() is read through {read}, which hands out "
            "bare Rows: a by-name read (row.name) of a Row is typed Any, so a column the "
            "select did not name fails only at runtime. Read it with .scalars() (one "
            "column, or select(Model) for typed attributes) or .tuples() (rows as typed "
            "tuples, unpacked by position)."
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
            f"The typed-query-results gate found {len(violations)} violation(s):",
            file=sys.stderr,
        )
        for violation in violations:
            print(f"  {violation}", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    raise SystemExit(main(sys.argv))
