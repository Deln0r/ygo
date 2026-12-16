package doc

import "runtime"

// goid returns the calling goroutine's ID, read from the first line of its
// stack trace ("goroutine 18 [running]:"), or 0 when that line cannot be
// read. Go gives goroutines no identity on purpose; ygo needs one in one
// place only: to tell a Load made by a callback of the commit that reports
// the subdocument (yjs reports it again there) from a Load made by another
// goroutine at the same time (reported once). runtime.Stack formats the
// trace, and its first line has had this form in every Go release; 0
// keeps the older behaviour (the Load is deduplicated), so a change in the
// format costs that one difference from yjs, not correctness.
func goid() uint64 {
	var buf [64]byte
	n := runtime.Stack(buf[:], false)
	return parseGoid(buf[:n])
}

// parseGoid reads the ID from the start of a stack trace; 0 when it is not
// "goroutine ", decimal digits that fit in a uint64 with no leading zero,
// and a space.
func parseGoid(b []byte) uint64 {
	const prefix = "goroutine "
	if len(b) < len(prefix) || string(b[:len(prefix)]) != prefix {
		return 0
	}
	b = b[len(prefix):]
	var id uint64
	i := 0
	for ; i < len(b) && b[i] >= '0' && b[i] <= '9'; i++ {
		if i == 0 && b[i] == '0' {
			return 0
		}
		digit := uint64(b[i] - '0')
		if id > (^uint64(0)-digit)/10 {
			return 0
		}
		id = id*10 + digit
	}
	if i == 0 || i == len(b) || b[i] != ' ' {
		return 0
	}
	return id
}
