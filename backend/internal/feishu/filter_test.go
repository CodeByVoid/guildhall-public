package feishu_test

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"strings"
	"testing"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/feishu"
	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
	"github.com/CodeByVoid/guildhall/backend/internal/testkit"
)

func TestFilterText_CredentialsAndInternalNetworks(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name      string
		input     string
		mustNot   []string
		mustKeep  []string
		isCredHit bool
	}{
		{
			name:      "openai and anthropic sk keys",
			input:     "keys sk-proj-abc1234567890XYZ and sk-ant-api03-SecretTokenValue123456",
			mustNot:   []string{"sk-proj-abc1234567890XYZ", "sk-ant-api03-SecretTokenValue123456"},
			mustKeep:  []string{"keys", feishu.RedactedMarker},
			isCredHit: true,
		},
		{
			name:      "github ghp ghs pat tokens",
			input:     "ghp_1234567890abcdefghij123456 and ghs_zyxwvutsrqponmlkjihg1234 and github_pat_11ABCDEF1234567890_secretvalue",
			mustNot:   []string{"ghp_1234567890abcdefghij123456", "ghs_zyxwvutsrqponmlkjihg1234", "github_pat_11ABCDEF1234567890_secretvalue"},
			mustKeep:  []string{feishu.RedactedMarker},
			isCredHit: true,
		},
		{
			name:      "slack xoxb and feishu cli_ id",
			input:     "bot xoxb-1234567890-abcdefghijk and app cli_a91b2c3d4e5f6789",
			mustNot:   []string{"xoxb-1234567890-abcdefghijk", "cli_a91b2c3d4e5f6789"},
			mustKeep:  []string{"bot", "app", feishu.RedactedMarker},
			isCredHit: true,
		},
		{
			name:      "bearer and basic authorization headers",
			input:     "Authorization: Bearer eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.secretpayload and Basic dXNlcjpzZWNyZXRwYXNzd29yZDEyMw==",
			mustNot:   []string{"eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9", "dXNlcjpzZWNyZXRwYXNzd29yZDEyMw=="},
			mustKeep:  []string{"Bearer " + feishu.RedactedMarker, "Basic " + feishu.RedactedMarker},
			isCredHit: true,
		},
		{
			name: "pem private key block and age key",
			input: "-----BEGIN EC PRIVATE KEY-----\nMHcCAQEEIPsecretkeymaterial\n-----END EC PRIVATE KEY-----\n" +
				"and AGE-SECRET-KEY-1QQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQ",
			mustNot:   []string{"MHcCAQEEIPsecretkeymaterial", "AGE-SECRET-KEY-1QQQQQQ"},
			mustKeep:  []string{feishu.RedactedMarker},
			isCredHit: true,
		},
		{
			name:      "signing cli password flags (§21.8)",
			input:     "MATCH_PASSWORD=supersecret storePassword=myStorePass -storepass androidPass signtool sign /f cert.pfx /p winPfxPass app.msix",
			mustNot:   []string{"supersecret", "myStorePass", "androidPass", "winPfxPass"},
			mustKeep:  []string{"MATCH_PASSWORD=" + feishu.RedactedMarker, "storePassword=" + feishu.RedactedMarker, "-storepass " + feishu.RedactedMarker, "/p " + feishu.RedactedMarker},
			isCredHit: true,
		},
		{
			name:      "internal hosts localhost and tailscale ts.net",
			input:     "reach https://guildhall-hub.tail1234.ts.net:8480/api or http://localhost:9480/metrics or macmini.local",
			mustNot:   []string{"guildhall-hub.tail1234.ts.net", "localhost:9480", "macmini.local"},
			mustKeep:  []string{feishu.RedactedMarker},
			isCredHit: false,
		},
		{
			name:      "loopback rfc1918 and tailscale cgnat IPs",
			input:     "ips: 127.0.0.1:8480, 10.24.0.9, 172.16.4.2, 192.168.10.55, 100.64.12.99, 100.101.202.3, [::1]:8480, ::1",
			mustNot:   []string{"127.0.0.1", "10.24.0.9", "172.16.4.2", "192.168.10.55", "100.64.12.99", "100.101.202.3", "::1"},
			mustKeep:  []string{feishu.RedactedMarker},
			isCredHit: false,
		},
		{
			name:      "public urls and semver preserved",
			input:     "Feishu open.feishu.cn release v1.2.3.4 build 42 dns 8.8.8.8",
			mustNot:   []string{feishu.RedactedMarker},
			mustKeep:  []string{"open.feishu.cn", "v1.2.3.4", "8.8.8.8"},
			isCredHit: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := feishu.FilterText(tc.input)
			for _, bad := range tc.mustNot {
				if strings.Contains(got, bad) {
					t.Errorf("FilterText(%q) leaked %q; got %q", tc.input, bad, got)
				}
			}
			for _, keep := range tc.mustKeep {
				if !strings.Contains(got, keep) {
					t.Errorf("FilterText(%q) missing expected %q; got %q", tc.input, keep, got)
				}
			}
			if cred := feishu.ContainsCredential(tc.input); cred != tc.isCredHit {
				t.Errorf("ContainsCredential = %v, want %v", cred, tc.isCredHit)
			}
		})
	}
}

func TestOutputFilter_SignerSecretHashesAndScopeCleanup(t *testing.T) {
	t.Parallel()

	f := feishu.NewOutputFilter(nil)
	rawSecret := "p12-passphrase-987654321"
	sum := sha256.Sum256([]byte(rawSecret))

	// Register via AddSecretHashHex (length + SHA-256 only, zero plaintext stored).
	if err := f.AddSecretHashHex(len(rawSecret), hex.EncodeToString(sum[:])); err != nil {
		t.Fatalf("AddSecretHashHex: %v", err)
	}
	got := f.FilterText("signer log leaked " + rawSecret + " inside output")
	if strings.Contains(got, rawSecret) {
		t.Fatalf("AddSecretHashHex failed to mask signer secret: %q", got)
	}
	if !strings.Contains(got, feishu.SigningRedactedMarker) {
		t.Fatalf("expected signing redaction marker %q, got %q", feishu.SigningRedactedMarker, got)
	}

	// Register another secret via AddSecretValue (covers raw, base64, hex forms) under a job scope.
	jobSecret := "AppleCertSecret!2026"
	f.AddSecretValue("job_sign_1", jobSecret)
	b64 := base64.StdEncoding.EncodeToString([]byte(jobSecret))
	hexForm := hex.EncodeToString([]byte(jobSecret))

	text := "raw=" + jobSecret + " b64=" + b64 + " hex=" + hexForm
	filtered := f.FilterText(text)
	for _, leak := range []string{jobSecret, b64, hexForm} {
		if strings.Contains(filtered, leak) {
			t.Fatalf("AddSecretValue failed to mask encoded form %q: %q", leak, filtered)
		}
	}

	// Dropping the signing job scope removes its temporary fingerprints (§21.8).
	f.RemoveScope("job_sign_1")
	afterDrop := f.FilterText("raw=" + jobSecret)
	if !strings.Contains(afterDrop, jobSecret) {
		t.Fatalf("expected scope removal to clear temporary signing fingerprint, got %q", afterDrop)
	}
}

// TestWP110_Acceptance2_PlantedSecretsMaskedBeforeFakeFeishu verifies WP-110 Acceptance 2:
// A planted API key, Bearer token, internal IP, Tailscale hostname, and registered signer secret
// in any reply or interactive card is masked BEFORE hitting FakeFeishu.
func TestWP110_Acceptance2_PlantedSecretsMaskedBeforeFakeFeishu(t *testing.T) {
	t.Parallel()

	clock := testkit.NewClock(time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC))
	srv := newFeishuTestServer(t, clock)

	client, err := feishu.NewClient(feishu.ClientConfig{
		APIBase:   srv.URL(),
		AppID:     srv.base.AppID(),
		AppSecret: secrets.NewSecret(srv.base.AppSecret()),
		Now:       clock.Now,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer client.Close()

	plantedAPIKey := "sk-live-planted-secret-key-9988776655"
	plantedBearer := "eyJhbGciOiJSUzI1NiIsInR5cCI6IkpXVCJ9.plantedBearerPayload"
	plantedIP := "100.64.42.19"
	plantedInternalIP := "192.168.88.12"
	plantedTSHost := "guildhall-mini.tail9988.ts.net"
	plantedSigner := "CertKeychainSecret_2026_X9"

	sum := sha256.Sum256([]byte(plantedSigner))
	if err := client.Filter().AddSecretHash(len(plantedSigner), sum); err != nil {
		t.Fatalf("AddSecretHash: %v", err)
	}

	ctx := context.Background()

	// 1. Send a plain text reply carrying all planted secrets/hosts/IPs.
	replyText := "Done! Key=" + plantedAPIKey +
		" Auth=Bearer " + plantedBearer +
		" Host=" + plantedTSHost +
		" TailIP=" + plantedIP +
		" LAN=" + plantedInternalIP +
		" Signer=" + plantedSigner
	if _, err := client.SendTextMessage(ctx, "open_id", "ou_member_1", replyText, "uuid-reply-1"); err != nil {
		t.Fatalf("SendTextMessage: %v", err)
	}

	// 2. Send an interactive alert card carrying all planted secrets/hosts/IPs.
	card := feishu.RenderAlertCard(feishu.LocaleEN, feishu.DeepLinkConfig{}, feishu.AlertCardData{
		AlertID:      "alr_sec_test",
		Kind:         "backup_failed",
		Severity:     "critical",
		Subject:      "Failed against " + plantedTSHost + " (" + plantedIP + ", " + plantedInternalIP + ") key " + plantedAPIKey + " Bearer " + plantedBearer + " signer " + plantedSigner,
		Source:       "backup",
		FirstSeen:    clock.Now(),
		LastSeen:     clock.Now(),
		Count:        1,
		RoutedToName: "Lin",
	})
	if _, err := client.SendCard(ctx, "open_id", "ou_member_1", card, "uuid-card-1"); err != nil {
		t.Fatalf("SendCard: %v", err)
	}

	sent := srv.base.SentMessages()
	if len(sent) != 2 {
		t.Fatalf("expected 2 messages recorded by FakeFeishu, got %d", len(sent))
	}
	forbidden := []string{
		plantedAPIKey,
		plantedBearer,
		plantedIP,
		plantedInternalIP,
		plantedTSHost,
		plantedSigner,
	}
	for i, m := range sent {
		for _, leak := range forbidden {
			if strings.Contains(m.Content, leak) {
				t.Errorf("message %d (%s) leaked %q to FakeFeishu! content=%s", i, m.MsgType, leak, m.Content)
			}
		}
		if !strings.Contains(m.Content, feishu.RedactedMarker) {
			t.Errorf("message %d expected %q marker in filtered payload: %s", i, feishu.RedactedMarker, m.Content)
		}
		if !strings.Contains(m.Content, feishu.SigningRedactedMarker) {
			t.Errorf("message %d expected %q marker in filtered payload: %s", i, feishu.SigningRedactedMarker, m.Content)
		}
	}
}
