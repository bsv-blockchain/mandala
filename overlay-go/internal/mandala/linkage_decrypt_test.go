package mandala

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"testing"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/wallet"
)

func mustProtoWallet(t testing.TB, k *ec.PrivateKey) *wallet.ProtoWallet {
	t.Helper()
	pw, err := wallet.NewProtoWallet(wallet.ProtoWalletArgs{Type: wallet.ProtoWalletArgsTypePrivateKey, PrivateKey: k})
	if err != nil {
		t.Fatal(err)
	}
	return pw
}

func mustKey(t testing.TB) *ec.PrivateKey {
	t.Helper()
	k, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	return k
}

// decryptLinkage must give exactly what go-sdk's ProtoWallet.Decrypt gives (the reference BRC-2 path), for
// valid and invalid protocol names and key IDs, tampered ciphertexts, and repeated provers (cache hits).
func TestDecryptLinkageMatchesProtoWallet(t *testing.T) {
	ctx := context.Background()
	overlay := mustKey(t)
	v, err := NewVerifier(fmt.Sprintf("%x", overlay.Serialize()))
	if err != nil {
		t.Fatal(err)
	}
	ref := mustProtoWallet(t, overlay)
	provers := []*ec.PrivateKey{mustKey(t), mustKey(t), mustKey(t)}
	names := []string{"mandala token", "MANDALA Token ", "a", "bad  name", "bad-name", "x protocol", strings.Repeat("a", 420)}
	keyIDs := []string{"1", "k 7", "", strings.Repeat("k", 800), strings.Repeat("k", 801)}
	cases, decrypted := 0, 0
	for round := 0; round < 2; round++ { // the second round hits the shared-secret cache
		for _, p := range provers {
			for _, name := range names {
				for _, keyID := range keyIDs {
					proto := wallet.Protocol{SecurityLevel: wallet.SecurityLevelEveryAppAndCounterparty, Protocol: "specific linkage revelation 2 " + name}
					// ciphertext from the prover's side when the args are valid; random bytes otherwise
					ct := make([]byte, 80)
					enc, encErr := mustProtoWallet(t, p).Encrypt(ctx, wallet.EncryptArgs{EncryptionArgs: wallet.EncryptionArgs{
						ProtocolID: proto, KeyID: keyID, Counterparty: wallet.Counterparty{Type: wallet.CounterpartyTypeOther, Counterparty: overlay.PubKey()},
					}, Plaintext: []byte{byte(round), 1, 2, 3}}, "")
					if encErr == nil {
						ct = enc.Ciphertext
					}
					for _, tamper := range []bool{false, true} {
						c := bytes.Clone(ct)
						if tamper {
							c[len(c)-1] ^= 1
						}
						want, wantErr := ref.Decrypt(ctx, wallet.DecryptArgs{EncryptionArgs: wallet.EncryptionArgs{
							ProtocolID: proto, KeyID: keyID, Counterparty: wallet.Counterparty{Type: wallet.CounterpartyTypeOther, Counterparty: p.PubKey()},
						}, Ciphertext: c}, "")
						got, gotErr := v.decryptLinkage(p.PubKey(), proto, keyID, c)
						if (wantErr != nil) != (gotErr != nil) {
							t.Fatalf("name %q keyID len %d tamper %v: err %v, reference err %v", name, len(keyID), tamper, gotErr, wantErr)
						}
						if wantErr == nil && !bytes.Equal(got, want.Plaintext) {
							t.Fatalf("name %q keyID len %d: plaintext %x, reference %x", name, len(keyID), got, want.Plaintext)
						}
						if wantErr == nil {
							decrypted++
						}
						cases++
					}
				}
			}
		}
	}
	if cases != 2*len(provers)*len(names)*len(keyIDs)*2 {
		t.Fatalf("ran %d cases", cases)
	}
	// valid: 3 names ("mandala token", "MANDALA Token ", "a": the prefix makes it long enough) x 3 key IDs
	// ("1", "k 7", 800 chars) x 3 provers x 2 rounds
	if decrypted != 3*3*len(provers)*2 {
		t.Fatalf("%d cases decrypted, want %d", decrypted, 3*3*len(provers)*2)
	}
}

// The cache is bounded: provers beyond its size evict the oldest, so a flood of fresh keys cannot grow memory.
func TestSharedSecretCacheIsBounded(t *testing.T) {
	c := newSharedSecretCache(2)
	var keys [3][33]byte
	for i := range keys {
		keys[i][0] = byte(i + 1)
		c.put(keys[i], []byte{byte(i)})
	}
	if _, ok := c.get(keys[0]); ok {
		t.Fatal("the oldest entry should be evicted")
	}
	for _, k := range keys[1:] {
		if _, ok := c.get(k); !ok {
			t.Fatalf("entry %x missing", k[0])
		}
	}
	if c.len() != 2 {
		t.Fatalf("len %d, want 2", c.len())
	}
}

func BenchmarkDecryptLinkage(b *testing.B) {
	ctx := context.Background()
	overlay, prover := mustKey(b), mustKey(b)
	v, err := NewVerifier(fmt.Sprintf("%x", overlay.Serialize()))
	if err != nil {
		b.Fatal(err)
	}
	proto := wallet.Protocol{SecurityLevel: wallet.SecurityLevelEveryAppAndCounterparty, Protocol: "specific linkage revelation 2 mandala token"}
	enc, err := mustProtoWallet(b, prover).Encrypt(ctx, wallet.EncryptArgs{EncryptionArgs: wallet.EncryptionArgs{
		ProtocolID: proto, KeyID: "1", Counterparty: wallet.Counterparty{Type: wallet.CounterpartyTypeOther, Counterparty: overlay.PubKey()},
	}, Plaintext: make([]byte, 32)}, "")
	if err != nil {
		b.Fatal(err)
	}
	ref := mustProtoWallet(b, overlay)
	b.Run("protowallet", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			if _, err := ref.Decrypt(ctx, wallet.DecryptArgs{EncryptionArgs: wallet.EncryptionArgs{
				ProtocolID: proto, KeyID: "1", Counterparty: wallet.Counterparty{Type: wallet.CounterpartyTypeOther, Counterparty: prover.PubKey()},
			}, Ciphertext: enc.Ciphertext}, ""); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("cached", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			if _, err := v.decryptLinkage(prover.PubKey(), proto, "1", enc.Ciphertext); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("uncached", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			v.secrets = newSharedSecretCache(1) // every call misses
			if _, err := v.decryptLinkage(prover.PubKey(), proto, "1", enc.Ciphertext); err != nil {
				b.Fatal(err)
			}
		}
	})
}
