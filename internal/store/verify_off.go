//go:build !ygoverify

package store

// verifySnapshots is set by the ygoverify build tag: every published state
// vector is checked against one built from the client lists.
const verifySnapshots = false

// Verify reports whether the ygoverify build tag is set: the packages that
// read published state vectors then also run their former map code and
// compare.
const Verify = verifySnapshots
