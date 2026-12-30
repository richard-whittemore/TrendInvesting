# Built today and not built yet

Each file apart from this README supplies one row of the [manual's status
table](../README.md#built-today-and-not-built-yet). Name it `NN-piece-name.md`
using a two-digit order prefix and a lowercase, hyphenated piece name.
The generator sorts by filename, so choose a prefix between adjacent rows
to insert a new piece.

Write a single table line with three cells and a trailing newline.

```markdown
| Piece name | What works today | What remains |
```

Use `\|` for a literal pipe. Write links relative to `docs/manual/README.md`,
where the table appears.

After editing, run `python3 scripts/built-table/built_table.py` from the
repository root and include the regenerated manual with your changes.
`make built-table` runs the tests and checks that the table is current.
