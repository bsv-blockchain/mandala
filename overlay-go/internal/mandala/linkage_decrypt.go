package mandala

import (
	"container/list"
	"crypto/hmac"
	"crypto/sha256"
	"errors"
	"fmt"
	"math/big"
	"regexp"
	"strings"
	"sync"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/wallet"
)

// decryptLinkage is go-sdk ProtoWallet.Decrypt (BRC-2) with counterparty = prover, without its repeated work.
// KeyDeriver.DeriveSymmetricKey computes the root shared secret S = a·P twice (once for the derived public key,
// once for the derived private key) and then multiplies the derived point again. With h = HMAC(S, invoice) and
// c = a + h, the symmetric key is the x of c·(P + h·G) = c·P + (c·h)·G: one variable-base and one fixed-base
// multiplication, and S comes from a cache keyed by the prover, who signs every output of their transfers.
// TestDecryptLinkageMatchesProtoWallet holds it to ProtoWallet.Decrypt.
func (v *Verifier) decryptLinkage(prover *ec.PublicKey, protocol wallet.Protocol, keyID string, ciphertext []byte) ([]byte, error) {
	invoice, err := invoiceNumber(protocol, keyID)
	if err != nil {
		return nil, err
	}
	secret, err := v.sharedSecret(prover)
	if err != nil {
		return nil, err
	}
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte(invoice))
	h := new(big.Int).SetBytes(mac.Sum(nil))
	curve := ec.S256()
	c := new(big.Int).Add(v.priv.D, h)
	c.Mod(c, curve.N)
	k := new(big.Int).Mul(c, h)
	k.Mod(k, curve.N)
	x1, y1 := curve.ScalarMult(prover.X, prover.Y, c.Bytes())
	x2, y2 := curve.ScalarBaseMult(k.Bytes())
	x, _ := curve.Add(x1, y1, x2, y2)
	return ec.NewSymmetricKey(x.Bytes()).Decrypt(ciphertext)
}

// sharedSecret is the compressed S = a·P, the HMAC key of every BRC-42 derivation with this prover.
func (v *Verifier) sharedSecret(prover *ec.PublicKey) ([]byte, error) {
	var key [33]byte
	copy(key[:], prover.Compressed())
	if s, ok := v.secrets.get(key); ok {
		return s, nil
	}
	if !prover.IsOnCurve(prover.X, prover.Y) {
		return nil, errors.New("public key not valid for secret derivation")
	}
	s := prover.Mul(v.priv.D).Compressed()
	v.secrets.put(key, s)
	return s, nil
}

var invoiceProtocolChars = regexp.MustCompile(`^[a-z0-9 ]+$`)

// invoiceNumber is go-sdk KeyDeriver.computeInvoiceNumber (v1.7.1), which is unexported.
func invoiceNumber(protocol wallet.Protocol, keyID string) (string, error) {
	if protocol.SecurityLevel < 0 || protocol.SecurityLevel > 2 {
		return "", errors.New("protocol security level must be 0, 1, or 2")
	}
	if len(keyID) > 800 || len(keyID) < 1 {
		return "", errors.New("key IDs must be 1 to 800 characters")
	}
	name := strings.ToLower(strings.TrimSpace(protocol.Protocol))
	if len(name) > 400 && (!strings.HasPrefix(name, "specific linkage revelation ") || len(name) > 430) {
		return "", errors.New("protocol name too long")
	}
	if len(name) < 5 {
		return "", errors.New("protocol names must be 5 characters or more")
	}
	if strings.Contains(name, "  ") || !invoiceProtocolChars.MatchString(name) || strings.HasSuffix(name, " protocol") {
		return "", fmt.Errorf("invalid protocol name %q", name)
	}
	return fmt.Sprintf("%d-%s-%s", protocol.SecurityLevel, name, keyID), nil
}

// sharedSecretCacheSize bounds the cache (a few hundred bytes an entry, a few MB full). A miss costs one
// multiplication, still less than ProtoWallet.Decrypt's two, so a flood of fresh prover keys cannot make
// decryption slower than before. The cached secrets live as long as the process, unlike go-sdk's: each one
// opens every BRC-2 message between the overlay and that prover. That adds nothing to what a memory dump already
// gives away, since the overlay's private key (Verifier.priv), from which each is computed, is in the same heap.
const sharedSecretCacheSize = 16384

// sharedSecretCache is a bounded LRU of prover key -> compressed shared secret.
type sharedSecretCache struct {
	mu  sync.Mutex
	max int
	ll  *list.List
	m   map[[33]byte]*list.Element
}

type sharedSecretEntry struct {
	key    [33]byte
	secret []byte
}

func newSharedSecretCache(max int) *sharedSecretCache {
	return &sharedSecretCache{max: max, ll: list.New(), m: make(map[[33]byte]*list.Element, max)}
}

func (c *sharedSecretCache) get(k [33]byte) ([]byte, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.m[k]
	if !ok {
		return nil, false
	}
	c.ll.MoveToFront(e)
	return e.Value.(*sharedSecretEntry).secret, true
}

func (c *sharedSecretCache) put(k [33]byte, secret []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e, ok := c.m[k]; ok {
		c.ll.MoveToFront(e)
		return
	}
	c.m[k] = c.ll.PushFront(&sharedSecretEntry{key: k, secret: secret})
	if c.ll.Len() > c.max {
		old := c.ll.Back()
		c.ll.Remove(old)
		delete(c.m, old.Value.(*sharedSecretEntry).key)
	}
}

func (c *sharedSecretCache) len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.ll.Len()
}
