package icloud_drive

// SRP-6a client used by Apple's idmsa sign-in.
// Ported from rclone's iclouddrive backend (MIT License, https://github.com/rclone/rclone).

import (
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math/big"
)

// RFC 5054 2048-bit group parameters (g=2, SHA-256).
var (
	srpN = mustParseBigHex(
		"AC6BDB41324A9A9BF166DE5E1389582FAF72B6651987EE07FC3192943DB56050" +
			"A37329CBB4A099ED8193E0757767A13DD52312AB4B03310DCD7F48A9DA04FD50" +
			"E8083969EDB767B0CF6095179A163AB3661A05FBD5FAAAE82918A9962F0B93B8" +
			"55F97993EC975EEAA80D740ADBF4FF747359D041D5C33EA71D281E446B14773B" +
			"CA97B43A23FB801676BD207A436C6481F1D2B9078717461A5B9D32E688F87748" +
			"544523B524B0D57D5EA77A2775D2ECFA032CFBDBF52FB37861602790" +
			"04E57AE6AF874E7303CE53299CCC041C7BC308D82A5698F3A8D0C38271AE35F8" +
			"E9DBFBB694B5C803D89F7AE435DE236D525F54759B65E372FCD68EF20FA7111F" +
			"9E4AFF73")
	srpG         = big.NewInt(2)
	srpNLenBytes = 2048 / 8
)

func mustParseBigHex(s string) *big.Int {
	b, ok := new(big.Int).SetString(s, 16)
	if !ok {
		panic("srp: bad hex constant for N")
	}
	return b
}

type srpClient struct {
	a  *big.Int
	A  *big.Int
	k  *big.Int
	M1 []byte
	M2 []byte
}

func newSRPClient() (*srpClient, error) {
	secret := make([]byte, 32)
	if _, err := rand.Read(secret); err != nil {
		return nil, fmt.Errorf("srp: rand.Read failed: %w", err)
	}
	a := new(big.Int).SetBytes(secret)
	return &srpClient{
		a: a,
		A: new(big.Int).Exp(srpG, a, srpN),
		k: srpMultiplier(),
	}, nil
}

func (c *srpClient) aBytes() []byte { return padToN(c.A) }

// processChallenge computes M1/M2 from the server's salt and B.
func (c *srpClient) processChallenge(username, derivedKey, salt, serverB []byte) error {
	B := new(big.Int).SetBytes(serverB)
	if B.Sign() <= 0 || B.Cmp(srpN) >= 0 {
		return fmt.Errorf("srp: invalid server-supplied B")
	}
	x := srpX(salt, derivedKey)
	u := srpU(c.A, B)
	if u.Sign() == 0 {
		return fmt.Errorf("srp: calculated u is zero")
	}
	K := srpHash(srpS(c.k, x, c.a, B, u))
	aB, bB := padToN(c.A), padToN(B)
	c.M1 = srpM1(username, salt, aB, bB, K)
	c.M2 = srpHash(aB, c.M1, K)
	return nil
}

// derivePassword implements Apple's s2k / s2k_fo password derivation.
func derivePassword(password string, salt []byte, iterations int, protocol string) ([]byte, error) {
	sum := sha256.Sum256([]byte(password))
	var input string
	switch protocol {
	case "s2k":
		input = string(sum[:])
	case "s2k_fo":
		input = hex.EncodeToString(sum[:])
	default:
		return nil, fmt.Errorf("unsupported SRP protocol: %q", protocol)
	}
	return pbkdf2.Key(sha256.New, input, salt, iterations, 32)
}

func padToN(n *big.Int) []byte {
	b := n.Bytes()
	if len(b) >= srpNLenBytes {
		return b
	}
	padded := make([]byte, srpNLenBytes)
	copy(padded[srpNLenBytes-len(b):], b)
	return padded
}

func srpHash(parts ...[]byte) []byte {
	h := sha256.New()
	for _, p := range parts {
		h.Write(p)
	}
	return h.Sum(nil)
}

// k = H(N | pad(g))
func srpMultiplier() *big.Int {
	return new(big.Int).SetBytes(srpHash(srpN.Bytes(), padToN(srpG)))
}

// x = H(salt | H(":" | derivedKey)); Apple omits the username.
func srpX(salt, derivedKey []byte) *big.Int {
	return new(big.Int).SetBytes(srpHash(salt, srpHash([]byte(":"), derivedKey)))
}

// u = H(pad(A) | pad(B))
func srpU(A, B *big.Int) *big.Int {
	return new(big.Int).SetBytes(srpHash(padToN(A), padToN(B)))
}

// S = (B - k*g^x) ^ (a + u*x) mod N
func srpS(k, x, a, B, u *big.Int) []byte {
	gx := new(big.Int).Exp(srpG, x, srpN)
	diff := new(big.Int).Sub(B, new(big.Int).Mul(k, gx))
	exp := new(big.Int).Add(a, new(big.Int).Mul(u, x))
	S := new(big.Int).Exp(diff, exp, srpN)
	S.Mod(S, srpN)
	return padToN(S)
}

// M1 = H(H(g) XOR H(N) | H(username) | salt | A | B | K)
func srpM1(username, salt, A, B, K []byte) []byte {
	hg := srpHash(padToN(srpG))
	hn := srpHash(srpN.Bytes())
	hxor := make([]byte, len(hg))
	for i := range hg {
		hxor[i] = hg[i] ^ hn[i]
	}
	return srpHash(hxor, srpHash(username), salt, A, B, K)
}
