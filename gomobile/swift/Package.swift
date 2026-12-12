// swift-tools-version:5.9
// Swift tests of the gomobile binding, run on an iOS simulator by check.sh
// (and by CI). Ygo.xcframework is built by check.sh next to a copy of this
// package; it is never committed.
import PackageDescription

let package = Package(
    name: "YgoSwift",
    platforms: [.iOS(.v15)],
    targets: [
        .binaryTarget(name: "Ygo", path: "Ygo.xcframework"),
        .testTarget(name: "YgoSwiftTests", dependencies: ["Ygo"]),
    ]
)
