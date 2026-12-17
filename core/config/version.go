package config

// SchemaVersion is the config registry schema version this build expects.
//
// Each file may carry a top-level "version" field. A file that carries a
// version differing from SchemaVersion is rejected loudly: a mismatched schema
// must never be silently accepted as if it were the current one — this is the
// IF-NOT-EXISTS lesson applied to the registry (a live table with the wrong
// columns is the classic failure the version check exists to prevent).
//
// A file that carries NO version field is accepted (the reader cannot invent a
// version), so the check only ever fires on a mismatched, present version. The
// deployment's files omit the field; see the report's contract questions.
const SchemaVersion = "1"
