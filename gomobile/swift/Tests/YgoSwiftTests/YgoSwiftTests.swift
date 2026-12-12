import XCTest
import Ygo

// What a Swift app calls, through the binding gobind makes. A listener's
// bytes are valid only during the call (gobind hands Go's bytes over without
// copying), so every recorder decodes them before it returns.

/// Collects decoded callback payloads; safe from any thread.
final class Recorder: @unchecked Sendable {
    private let lock = NSLock()
    private var items: [String] = []

    func add(_ data: Data?) {
        let s = data.flatMap { String(data: $0, encoding: .utf8) } ?? "<nil>"
        lock.lock()
        items.append(s)
        lock.unlock()
    }

    var all: [String] {
        lock.lock()
        defer { lock.unlock() }
        return items
    }
}

final class TextListener: NSObject, GomobileTextChangeListenerProtocol {
    let rec = Recorder()
    func onTextChange(_ deltaJSON: Data?) { rec.add(deltaJSON) }
}

final class XmlListener: NSObject, GomobileXmlChangeListenerProtocol {
    let rec = Recorder()
    func onXmlChange(_ eventJSON: Data?) { rec.add(eventJSON) }
}

final class SubdocsListener: NSObject, GomobileSubdocsListenerProtocol {
    var events: [GomobileSubdocsEvent] = []
    func onSubdocs(_ e: GomobileSubdocsEvent?) {
        if let e { events.append(e) }
    }
}

final class YgoSwiftTests: XCTestCase {
    func testTextSyncsBetweenDocuments() throws {
        let a = try XCTUnwrap(GomobileNewDoc())
        let b = try XCTUnwrap(GomobileNewDoc())
        let l = TextListener()
        a.text("t")?.observeChanges(l)
        try a.text("t")?.insert(at: 0, s: "héllo 👋")
        XCTAssertEqual(l.rec.all, [#"[{"insert":"héllo 👋"}]"#])
        try b.applyUpdate(a.encodeStateAsUpdate())
        XCTAssertEqual(b.text("t")?.string(), "héllo 👋")
    }

    func testThrowingMethodsThrow() throws {
        let d = try XCTUnwrap(GomobileNewDoc())
        XCTAssertThrowsError(try d.applyUpdate(Data([0xff, 0xff, 0xff])))
        XCTAssertThrowsError(try d.text("t")?.insert(at: -1, s: "x"))
        XCTAssertEqual(d.text("t")?.string(), "")
    }

    func testClientIDs() throws {
        var err: NSError?
        for id: Int64 in [1, 42, (1 << 32) + 5, (1 << 53) - 1] {
            err = nil
            let d = try XCTUnwrap(GomobileNewDocWithClientID64(id, &err), "\(id): \(String(describing: err))")
            XCTAssertEqual(d.clientID64(), id)
            XCTAssertEqual(GomobileDoc(clientID64: id)?.clientID64(), id)
        }
        for id: Int64 in [0, -1, 1 << 53] {
            err = nil
            XCTAssertNil(GomobileNewDocWithClientID64(id, &err))
            XCTAssertTrue(err?.localizedDescription.contains("client ID \(id)") ?? false, "\(id): \(String(describing: err))")
            XCTAssertNil(GomobileDoc(clientID64: id))
        }
        err = nil
        XCTAssertEqual(GomobileNewAwarenessWithClientID64(0, &err)?.clientID64(), 0)
        XCTAssertNil(err)
        XCTAssertNil(GomobileNewAwarenessWithClientID64(-1, &err))
        XCTAssertNotNil(err)
        XCTAssertEqual(GomobileAwareness(clientID64: (1 << 53) - 1)?.clientID64(), (1 << 53) - 1)
    }

    func testXmlListenerGetsASnapshot() throws {
        let d = try XCTUnwrap(GomobileNewDoc())
        let l = XmlListener()
        let frag = try XCTUnwrap(d.xmlFragment("x"))
        frag.observeChanges(l)
        _ = frag.insertElement(0, nodeName: "p")
        XCTAssertEqual(l.rec.all.count, 1)
        XCTAssertTrue(l.rec.all.first?.contains(#""nodeName":"p""#) ?? false, l.rec.all.description)
    }

    func testSubdocumentEventOutlivesTheCallback() throws {
        var err: NSError?
        let parent = try XCTUnwrap(GomobileNewDoc())
        let l = SubdocsListener()
        parent.observeSubdocs(l)
        let sub = try XCTUnwrap(GomobileNewDocWithOptionsJSON(Data(#"{"guid":"notes","autoLoad":true}"#.utf8), &err))
        try parent.map("files")?.setSubdoc("n", sub: sub)
        // The event object is read after its callback returned.
        let e = try XCTUnwrap(l.events.first)
        XCTAssertEqual(e.addedCount(), 1)
        XCTAssertEqual(e.added(0)?.guid(), "notes")
        let got = try XCTUnwrap(parent.map("files")?.getSubdoc("n"))
        XCTAssertTrue(got.isSameDocument(sub))
    }

    func testListenerReplacedAndKeptAlive() throws {
        let d = try XCTUnwrap(GomobileNewDoc())
        let second = TextListener()
        do {
            // Set in a scope that ends: the document keeps the listener.
            let first = TextListener()
            d.text("t")?.observeChanges(first)
        }
        d.text("t")?.observeChanges(second)
        try d.text("t")?.insert(at: 0, s: "x")
        XCTAssertEqual(second.rec.all, [#"[{"insert":"x"}]"#])
        let kept = try XCTUnwrap(GomobileNewDoc())
        let rec: Recorder
        do {
            let l = TextListener()
            rec = l.rec
            kept.text("t")?.observeChanges(l)
        }
        try kept.text("t")?.insert(at: 0, s: "y")
        XCTAssertEqual(rec.all, [#"[{"insert":"y"}]"#])
    }

    func testEditsFromManyThreads() throws {
        let d = try XCTUnwrap(GomobileNewDoc())
        let l = TextListener()
        let text = try XCTUnwrap(d.text("t"))
        text.observeChanges(l)
        let n = 64
        DispatchQueue.concurrentPerform(iterations: n) { _ in
            try? text.insert(at: 0, s: "a")
        }
        XCTAssertEqual(text.string().count, n)
        XCTAssertEqual(l.rec.all.count, n)
    }

    func testMapStrings() throws {
        let a = try XCTUnwrap(GomobileNewDoc())
        let b = try XCTUnwrap(GomobileNewDoc())
        a.map("m")?.setString("k", value: "v")
        try b.applyUpdate(a.encodeStateAsUpdate())
        XCTAssertEqual(b.map("m")?.getString("k"), "v")
    }
}
