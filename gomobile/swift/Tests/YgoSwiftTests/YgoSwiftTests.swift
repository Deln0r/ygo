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

final class MapListener: NSObject, GomobileMapChangeListenerProtocol {
    let rec = Recorder()
    func onMapChange(_ keysJSON: Data?) { rec.add(keysJSON) }
}

final class XmlListener: NSObject, GomobileXmlChangeListenerProtocol {
    let rec = Recorder()
    func onXmlChange(_ eventJSON: Data?) { rec.add(eventJSON) }
}

final class DeepListener: NSObject, GomobileDeepChangeListenerProtocol {
    let rec = Recorder()
    func onDeepChange(_ eventsJSON: Data?) { rec.add(eventsJSON) }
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
        let t = try XCTUnwrap(d.text("t"))
        let first = TextListener()
        let second = TextListener()
        t.observeChanges(first)
        t.observeChanges(second) // replaces first on this handle
        try t.insert(at: 0, s: "x")
        XCTAssertEqual(first.rec.all, [])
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
        let errors = Recorder()
        DispatchQueue.concurrentPerform(iterations: n) { i in
            do {
                try text.insert(at: 0, s: "a")
            } catch {
                errors.add(Data("\(i): \(error)".utf8))
            }
        }
        XCTAssertEqual(errors.all, [])
        XCTAssertEqual(text.string(), String(repeating: "a", count: n))
        let events = l.rec.all
        XCTAssertEqual(events.count, n)
        // Each event is the delta of one insert at the front.
        for e in events {
            XCTAssertEqual(e, #"[{"insert":"a"}]"#)
        }
    }

    func testMapListener() throws {
        let d = try XCTUnwrap(GomobileNewDoc())
        let m = try XCTUnwrap(d.map("m"))
        let l = MapListener()
        m.observeChanges(l)
        m.setString("k", value: "v")
        m.setString("k", value: "w")
        XCTAssertEqual(l.rec.all, [#"{"k":{"action":"add"}}"#, #"{"k":{"action":"update","oldValue":"v"}}"#])
    }

    func testDeepListenerOnNestedMap() throws {
        let d = try XCTUnwrap(GomobileNewDoc())
        let rec: Recorder
        do {
            // Neither the listener nor the handle is kept by the test.
            let l = DeepListener()
            rec = l.rec
            d.map("m")?.observeDeepChanges(l)
        }
        let nested = try XCTUnwrap(d.map("m")?.setMap("x"))
        nested.setString("k", value: "v")
        XCTAssertEqual(rec.all, [
            #"[{"keys":{"x":{"action":"add","value":null}},"kind":"map","path":[]}]"#,
            #"[{"keys":{"k":{"action":"add","value":"v"}},"kind":"map","path":["x"]}]"#,
        ])
        // On one handle a new listener replaces the old one and nil
        // detaches it; another handle's listener (the first) is its own and
        // stays registered.
        let m = try XCTUnwrap(d.map("m"))
        let second = DeepListener()
        let third = DeepListener()
        m.observeDeepChanges(second)
        nested.setString("k", value: "w")
        m.observeDeepChanges(third) // replaces second
        nested.setString("k", value: "x")
        m.observeDeepChanges(nil)
        nested.setString("k", value: "z")
        XCTAssertEqual(second.rec.all.count, 1)
        XCTAssertEqual(third.rec.all, [#"[{"keys":{"k":{"action":"update","oldValue":"w","value":"x"}},"kind":"map","path":["x"]}]"#])
        XCTAssertEqual(rec.all.count, 5)
    }

    func testMapStrings() throws {
        let a = try XCTUnwrap(GomobileNewDoc())
        let b = try XCTUnwrap(GomobileNewDoc())
        a.map("m")?.setString("k", value: "v")
        try b.applyUpdate(a.encodeStateAsUpdate())
        XCTAssertEqual(b.map("m")?.getString("k"), "v")
    }
}
