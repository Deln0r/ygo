package protocol_test

import (
	"bufio"
	"bytes"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/Deln0r/ygo"
	"github.com/Deln0r/ygo/internal/lib0"
	"github.com/Deln0r/ygo/protocol"
)

// The test's own message types, which the peer reads (an application
// extension of the envelope).
const (
	messageCommand protocol.MessageType = 100
	messageReport  protocol.MessageType = 101
)

// TestYProtocolsPeer syncs a ygo document with a y-protocols 1.0.7 peer in
// Node (testdata/gen/protocol-peer.mjs) over stdin and stdout, records both
// ways, with this package alone: both step 1s, both step 2s, then a live
// change each way, and both texts end equal.
//
//	YGO_PROTOCOL_PEER_REQUIRE=1   fail, not skip, without node or the peer's modules
func TestYProtocolsPeer(t *testing.T) {
	node, err := exec.LookPath("node")
	if err == nil {
		_, err = os.Stat("../testdata/gen/node_modules/y-protocols/sync.js")
	}
	if err != nil {
		if os.Getenv("YGO_PROTOCOL_PEER_REQUIRE") == "1" {
			t.Fatalf("node or testdata/gen/node_modules: %v", err)
		}
		t.Skipf("node or testdata/gen/node_modules: %v", err)
	}
	cmd := exec.Command(node, "../testdata/gen/protocol-peer.mjs")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()

	// Everything to the peer goes through one writer goroutine, so the
	// OnUpdate callback only stages.
	out := make(chan []byte, 256)
	writerDone := make(chan struct{})
	go func() {
		defer close(writerDone)
		for m := range out {
			if err := protocol.WriteRecord(stdin, m); err != nil {
				return
			}
		}
	}()
	command := func(c string) {
		out <- lib0.WriteVarString(lib0.WriteVarUint(nil, uint64(messageCommand)), c)
	}

	type peer struct{}
	d := ygo.NewDocWithOptions(ygo.Options{ClientID: 77})
	text := ygo.NewText(d, "t")
	edit := func(s string) {
		txn := d.WriteTxn()
		_ = text.Insert(txn, text.Length(), s)
		txn.Commit()
	}
	read := func() string {
		r := d.ReadTxn()
		defer r.Close()
		return text.String()
	}
	edit("from go;")
	unsub := d.OnUpdate(func(u []byte, origin any) {
		if _, remote := origin.(peer); remote {
			return
		}
		out <- protocol.EncodeSyncMessage(protocol.EncodeUpdate(bytes.Clone(u)))
	})
	defer unsub()
	out <- protocol.EncodeSyncMessage(protocol.StartSync(d))

	reports := make(chan string, 8)
	failures := make(chan error, 8)
	go func() {
		br := bufio.NewReader(stdout)
		for {
			rec, err := protocol.ReadRecord(br, 1<<20)
			if err != nil {
				return
			}
			m, _, err := protocol.Read(rec)
			if err != nil {
				failures <- err
				return
			}
			switch m.Type {
			case protocol.MessageSync:
				reply, err := protocol.HandleSync(d, m.Sync, peer{})
				if err != nil {
					failures <- err
					return
				}
				if reply != nil {
					out <- protocol.EncodeSyncMessage(reply)
				}
			case messageReport:
				s, _, err := lib0.ReadVarString(m.Payload)
				if err != nil {
					failures <- err
					return
				}
				reports <- s
			}
		}
	}()

	waitText := func(what string, cond func(string) bool) {
		t.Helper()
		deadline := time.Now().Add(10 * time.Second)
		for !cond(read()) {
			select {
			case err := <-failures:
				t.Fatalf("%s: %v", what, err)
			default:
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s: ygo has %q; peer stderr: %s", what, read(), stderr.String())
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	report := func() string {
		t.Helper()
		command("report")
		select {
		case s := <-reports:
			return s
		case err := <-failures:
			t.Fatal(err)
		case <-time.After(10 * time.Second):
			t.Fatalf("no report; peer stderr: %s", stderr.String())
		}
		return ""
	}

	waitText("the peer's state", func(s string) bool { return strings.Contains(s, "from js;") })
	if js := report(); js != read() {
		t.Fatalf("after the handshake: peer %q, ygo %q", js, read())
	}

	edit("go edit;")
	command("edit")
	waitText("the peer's live edit", func(s string) bool { return strings.Contains(s, "js edit;") })
	js := report()
	if !strings.Contains(js, "go edit;") || js != read() {
		t.Fatalf("after live edits: peer %q, ygo %q", js, read())
	}

	command("bye")
	close(out)
	<-writerDone
	_ = stdin.Close()
	if err := cmd.Wait(); err != nil {
		t.Fatalf("peer: %v; stderr: %s", err, stderr.String())
	}
}
