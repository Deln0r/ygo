#!/usr/bin/env bash
# Binds the gomobile package for iOS and runs the Swift tests of
# gomobile/swift on an iOS simulator; CI runs it on macOS (job gomobile-ios).
# Everything is built in a work directory: the checkout is not changed.
#
# usage: gomobile/swift/check.sh
#   MOBILE         golang.org/x/mobile version (default: the one CI pins)
#   DEVELOPER_DIR  the Xcode to use (default: xcode-select's)
#   WORK           work directory (default: a new temporary one; kept on failure)
# Needs Go, gomobile and gobind (of MOBILE) on PATH, and Xcode.
set -euo pipefail

here=$(cd "$(dirname "$0")" && pwd)
repo=$(cd "$here/../.." && pwd)
MOBILE=${MOBILE:-v0.0.0-20261011034528-197770444867}
work=${WORK:-$(mktemp -d)}
mkdir -p "$work"
work=$(cd "$work" && pwd) # the steps below change directory
sim=""
log() { printf '%s check.sh: %s\n' "$(date -u +%H:%M:%S)" "$*"; }

# within SECONDS CMD...: runs CMD in a process group of its own and, after
# SECONDS, ends the whole group (TERM, then KILL after 10 s) and returns 124.
# macOS has no timeout command, and a Go program ignores SIGALRM, so the
# command is supervised rather than given an alarm.
within() {
	perl -e '
		my $secs = shift;
		my $pid = fork() // die "fork: $!";
		if ($pid == 0) { setpgrp(0, 0); exec @ARGV or die "exec $ARGV[0]: $!"; }
		setpgrp($pid, $pid);
		$SIG{ALRM} = sub {
			print STDERR "check.sh: timed out after ${secs}s: @ARGV\n";
			kill "TERM", -$pid;
			sleep 10;
			kill "KILL", -$pid;
			waitpid($pid, 0);
			exit 124;
		};
		alarm $secs;
		waitpid($pid, 0);
		exit($? & 127 ? 128 + ($? & 127) : $? >> 8);
	' "$@"
}

cleanup() {
	local st=$?
	if [ -n "$sim" ]; then
		xcrun simctl shutdown "$sim" >/dev/null 2>&1 || true
		xcrun simctl delete "$sim" >/dev/null 2>&1 || true
	fi
	if [ "$st" -eq 0 ] && [ -z "${WORK:-}" ]; then
		rm -rf "$work"
	elif [ "$st" -ne 0 ]; then
		log "failed (status $st); logs in $work"
	fi
	exit "$st"
}
trap cleanup EXIT

log "Xcode: $(xcode-select -p 2>/dev/null) ${DEVELOPER_DIR:+(DEVELOPER_DIR=$DEVELOPER_DIR)}; $(xcodebuild -version | head -1); work $work"

# 1. A copy of the gomobile module, bound against this checkout's core.
sum_before=$(shasum "$repo/gomobile/go.mod" "$repo/gomobile/go.sum")
mkdir -p "$work/mod"
find "$repo/gomobile" -maxdepth 1 -type f -exec cp {} "$work/mod/" \;
(
	cd "$work/mod"
	export GOWORK=off
	go mod edit -replace "github.com/Deln0r/ygo=$repo" -replace "github.com/Deln0r/ygo/persist/sqlite=$repo/persist/sqlite"
	# The checkout's persist/sqlite may need newer modules than gomobile's
	# go.sum lists (it pins the published one).
	go mod tidy
	go get "golang.org/x/mobile/bind@$MOBILE" >/dev/null
	core=$(go list -m -f '{{.Dir}}' github.com/Deln0r/ygo)
	if [ "$core" != "$repo" ]; then
		echo "the core resolves to $core, not the checkout $repo" >&2
		exit 1
	fi
	log "binding for iOS"
	within 900 gomobile bind -target=ios,iossimulator -o "$work/Ygo.xcframework" . >"$work/bind.log" 2>&1 || {
		cat "$work/bind.log" >&2
		exit 1
	}
)
if [ "$(shasum "$repo/gomobile/go.mod" "$repo/gomobile/go.sum")" != "$sum_before" ]; then
	echo "the checkout's gomobile/go.mod or go.sum changed" >&2
	exit 1
fi

# 2. Both slices, with the architectures an app links.
fw="$work/Ygo.xcframework"
libs=$(plutil -extract AvailableLibraries json -o - "$fw/Info.plist")
for id in ios-arm64 ios-arm64_x86_64-simulator; do
	case "$libs" in
	*"\"$id\""*) ;;
	*) echo "Ygo.xcframework has no $id slice: $libs" >&2; exit 1 ;;
	esac
done
dev=$(lipo -archs "$fw/ios-arm64/Ygo.framework/Ygo")
simarch=$(lipo -archs "$fw/ios-arm64_x86_64-simulator/Ygo.framework/Ygo")
[ "$dev" = "arm64" ] || { echo "device slice: $dev, want arm64" >&2; exit 1; }
case " $simarch " in *" arm64 "*) ;; *) echo "simulator slice: $simarch, no arm64" >&2; exit 1 ;; esac
case " $simarch " in *" x86_64 "*) ;; *) echo "simulator slice: $simarch, no x86_64" >&2; exit 1 ;; esac
log "slices: device $dev, simulator $simarch"

# 3. The Swift package, copied next to the framework.
mkdir -p "$work/pkg"
cp -R "$here/Package.swift" "$here/Tests" "$work/pkg/"
cp -R "$fw" "$work/pkg/Ygo.xcframework"
cd "$work/pkg"

# The tests link against the device slice (build only: no device here).
log "building the tests for a device"
within 900 xcodebuild build-for-testing -scheme YgoSwift-Package -destination generic/platform=iOS \
	-derivedDataPath "$work/dd-device" CODE_SIGNING_ALLOWED=NO >"$work/device.log" 2>&1 || {
	tail -40 "$work/device.log" >&2
	exit 1
}

# 4. A simulator of our own: the newest available iOS runtime and an iPhone
# it supports.
read -r runtime devtype < <(xcrun simctl list -j runtimes devicetypes | python3 -c '
import json, sys
d = json.load(sys.stdin)
rts = [r for r in d["runtimes"] if r.get("platform") == "iOS" and r.get("isAvailable")]
rts.sort(key=lambda r: [int(x) for x in r["version"].split(".")])
for r in reversed(rts):
    phones = [t for t in r.get("supportedDeviceTypes", []) if t.get("productFamily") == "iPhone"]
    if phones:
        print(r["identifier"], phones[-1]["identifier"])
        break
') || true
if [ -z "${runtime:-}" ] || [ -z "${devtype:-}" ]; then
	echo "no available iOS runtime with an iPhone device type" >&2
	xcrun simctl list runtimes >&2
	exit 1
fi
sim=$(xcrun simctl create "ygo-check-$$" "$devtype" "$runtime")
log "simulator $sim ($devtype, $runtime)"
within 600 xcrun simctl boot "$sim"
within 600 xcrun simctl bootstatus "$sim" -b >/dev/null

# 5. The tests, and proof from the result bundle that every one ran and passed.
log "testing"
status=0
within 900 xcodebuild test -scheme YgoSwift-Package -destination "id=$sim" \
	-derivedDataPath "$work/dd-sim" -resultBundlePath "$work/result.xcresult" \
	-test-timeouts-enabled YES -default-test-execution-time-allowance 60 >"$work/test.log" 2>&1 || status=$?
xcrun xcresulttool get test-results tests --path "$work/result.xcresult" >"$work/tests.json" || {
	tail -40 "$work/test.log" >&2
	echo "no readable result bundle (xcodebuild status $status)" >&2
	exit 1
}
python3 - "$work/tests.json" "$here"/Tests/YgoSwiftTests/*.swift <<'PY'
import json, re, sys
from collections import Counter
# Expected: Class/testName for each test method in the sources.
want = []
for path in sys.argv[2:]:
    cls = None
    for line in open(path, encoding="utf-8"):
        m = re.match(r"\s*(?:final\s+)?class\s+(\w+)\s*:\s*XCTestCase\b", line)
        if m:
            cls = m.group(1)
            continue
        m = re.match(r"\s*func\s+(test\w*)\s*\(", line)
        if m and cls:
            want.append(f"{cls}/{m.group(1)}")
# Got: Class/testName and result of each test case in the result bundle.
got = []
def walk(n, suite):
    if n.get("nodeType") == "Test Suite":
        suite = n.get("name")
    if n.get("nodeType") == "Test Case":
        got.append((f"{suite}/{n['name'].split('(')[0]}", n.get("result")))
    for c in n.get("children", []):
        walk(c, suite)
for n in json.load(open(sys.argv[1])).get("testNodes", []):
    walk(n, None)
ran = Counter(name for name, _ in got)
passed = Counter(name for name, r in got if r == "Passed")
print(f"{len(want)} tests expected, {len(got)} ran, {sum(passed.values())} passed")
problems = []
if not want:
    problems.append("no tests found in the sources")
if ran != Counter(want):
    problems.append(f"ran {sorted(ran.elements())}, want {sorted(want)}")
problems += [f"{name}: {r}" for name, r in got if r != "Passed"]
if problems:
    print("not passed:", "; ".join(problems))
    sys.exit(1)
PY
if [ "$status" -ne 0 ]; then
	tail -40 "$work/test.log" >&2
	echo "xcodebuild test exited $status" >&2
	exit "$status"
fi
log "ok"
