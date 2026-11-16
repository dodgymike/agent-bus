package e2e

import (
	"encoding/base64"
	"path/filepath"
	"testing"

	"github.com/dodgymike/agent-bus/client"
)

// pinPeers pins each sender's messaging public key in reader's trust store
// (SIGN-9: a reader delivers only messages whose signature verifies against
// the key pinned for the sender; an unpinned sender's messages are
// quarantined).
//
// It reads the sender's key from the sender's OWN credential store, which is
// this test's out-of-band channel, and pins it with DirKeyRing.PinIfAbsent,
// the primitive `agent-busctl trust add` uses. The CLI is not used here
// because `trust add <id> --fingerprint` refuses a sender on another bus (a
// bus attests only its own agents); a sender on another bus is pinned from the
// CLI with `trust add <id> --public-key <b64> --fingerprint <hex>`
// (SIGN-9-FU-XBUS-PIN), which TestCrossBusPinEndToEnd exercises. This helper
// pins directly so the fixtures need no CLI process. The same-bus
// CLI path is exercised by cmd/agent-busctl TestReceiveVerificationCompiledCLI.
func pinPeers(t *testing.T, reader agent, senders ...agent) {
	t.Helper()
	ring := client.NewDirKeyRing(filepath.Join(reader.identity, client.TrustedKeysDirName))
	for _, s := range senders {
		c, err := client.New(client.Config{IdentityDir: s.identity, AgentID: s.id})
		if err != nil {
			t.Fatalf("opening %s's store: %v", s.id, err)
		}
		_, enc, err := c.MessagingPublicKey()
		if err != nil {
			t.Fatalf("reading %s's messaging key: %v", s.id, err)
		}
		pub, err := base64.StdEncoding.DecodeString(enc)
		if err != nil {
			t.Fatalf("decoding %s's messaging key: %v", s.id, err)
		}
		if _, err := ring.PinIfAbsent(s.id, pub); err != nil {
			t.Fatalf("pinning %s in %s's trust store: %v", s.id, reader.id, err)
		}
	}
}
