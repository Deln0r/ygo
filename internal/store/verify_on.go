//go:build ygoverify

package store

const verifySnapshots = true

// Verify reports whether the ygoverify build tag is set: the packages that
// read published state vectors then also run their former map code and
// compare.
const Verify = verifySnapshots
