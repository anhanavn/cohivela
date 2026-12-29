// Package archtest checks, as a test, which package may import which: the
// forbidden edges of architecture/08-system-design.md §8.6 and of the
// GO-LAYOUT rules in conventions/go.md. It contains no production code.
//
// The test reads the import declarations from the source files under cmd/ and
// internal/ instead of asking the go command for the dependencies of the
// current build, so that a file behind a build constraint for another
// operating system is checked too.
package archtest
