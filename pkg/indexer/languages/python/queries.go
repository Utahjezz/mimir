package python

// CallQueries captures direct function and method call sites in Python.
// Matches:
//   - plain calls: foo()
//   - attribute/method calls: obj.method(), with obj as @operand
//
// Functions and classes used as values are found by pyFile in the indexer.
const CallQueries = `
(call
  function: (identifier) @callee) @call

(call
  function: (attribute
    object: (_) @operand
    attribute: (identifier) @callee)) @call
`

// ImportQueries contains tree-sitter query patterns for Python import extraction.
// Matches import_statement and import_from_statement nodes:
//   - plain import:          import os                  → path="os", alias=""
//   - aliased import:        import os as op_sys        → path="os", alias="op_sys"
//   - from import:           from os import path        → path="os", alias=""
//   - from relative import:  from . import something    → path=".", alias=""
//
// Each match yields a @path capture (dotted_name or relative_import text) and
// an optional @alias capture (the identifier after 'as').
const ImportQueries = `
(import_statement
  (dotted_name) @path) @import

(import_statement
  (aliased_import
    (dotted_name) @path
    (identifier) @alias)) @import

(import_from_statement
  module_name: (dotted_name) @path) @import

(import_from_statement
  module_name: (relative_import) @path) @import
`

// Queries contains tree-sitter query patterns for Python symbol extraction:
// every function and class, wherever it is defined (at the top level, in a
// class, in another function, under an if or a try).
//
// The indexer turns a @function directly in a class into a method, and extends
// a decorated definition to include its decorators.
const Queries = `
(function_definition
  name: (identifier) @name) @function

(class_definition
  name: (identifier) @name) @class
`
