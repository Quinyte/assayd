// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/types"
)

// TestGenerateEpochLength verifies the epoch is exactly 26 characters.
// MUTATION: change epochLength → this FAILS
func TestGenerateEpochLength(t *testing.T) {
	epoch, err := generateEpoch()
	if err != nil {
		t.Fatalf("generateEpoch: %v", err)
	}
	if len(epoch) != epochLength {
		t.Errorf("epoch length = %d, want %d", len(epoch), epochLength)
	}
}

// TestGenerateEpochLowercaseBase32 verifies the epoch is lowercase unpadded base32.
// MUTATION: use standard encoding → this FAILS
func TestGenerateEpochLowercaseBase32(t *testing.T) {
	epoch, err := generateEpoch()
	if err != nil {
		t.Fatalf("generateEpoch: %v", err)
	}
	for _, c := range epoch {
		isLowerLetter := c >= 'a' && c <= 'z'
		isBase32Digit := c >= '2' && c <= '7'
		if !isLowerLetter && !isBase32Digit {
			t.Errorf("epoch contains invalid character %c, want lowercase base32 (a-z, 2-7)", c)
		}
	}
}

// TestGenerateEpochRandomness verifies that two epochs are different.
// MUTATION: return constant → this FAILS
func TestGenerateEpochRandomness(t *testing.T) {
	epoch1, err := generateEpoch()
	if err != nil {
		t.Fatalf("generateEpoch: %v", err)
	}
	epoch2, err := generateEpoch()
	if err != nil {
		t.Fatalf("generateEpoch: %v", err)
	}
	if epoch1 == epoch2 {
		t.Error("two epochs should not be equal")
	}
}

// TestFormatTokenShape verifies the token format is <UID>-<epoch>.
// MUTATION: use different separator → this FAILS
func TestFormatTokenShape(t *testing.T) {
	uid := types.UID("12345678-1234-1234-1234-123456789012")
	epoch := "abcdefghijklmnopqrstuvwxyz"
	token := formatToken(uid, epoch)

	// Token should be 36 (UID) + 1 (-) + 26 (epoch) = 63 characters
	if len(token) != 63 {
		t.Errorf("token length = %d, want 63", len(token))
	}

	// Token should start with the UID
	if !strings.HasPrefix(token, string(uid)) {
		t.Errorf("token does not start with UID: %s", token)
	}

	// Token should have a hyphen at position 36
	if token[36] != '-' {
		t.Errorf("token[36] = %c, want '-'", token[36])
	}

	// Token should end with the epoch
	if !strings.HasSuffix(token, epoch) {
		t.Errorf("token does not end with epoch: %s", token)
	}
}

// TestParseTokenValid verifies parsing a valid token.
// MUTATION: skip length check → this may not catch invalid tokens
func TestParseTokenValid(t *testing.T) {
	uid := "12345678-1234-1234-1234-123456789012"
	epoch := "abcdefghijklmnopqrstuvwxyz"
	token := uid + "-" + epoch

	gotUID, gotEpoch, ok := parseToken(token)
	if !ok {
		t.Fatal("parseToken returned not ok for valid token")
	}
	if gotUID != uid {
		t.Errorf("parseToken UID = %s, want %s", gotUID, uid)
	}
	if gotEpoch != epoch {
		t.Errorf("parseToken epoch = %s, want %s", gotEpoch, epoch)
	}
}

// TestParseTokenInvalid verifies parsing invalid tokens.
func TestParseTokenInvalid(t *testing.T) {
	cases := []struct {
		name  string
		token string
	}{
		{"empty", ""},
		{"too short", "abc-def"},
		{"no hyphen", "12345678123412341234123456789012abcdefghijklmnopqrstuvwxyz12"},
		{"wrong hyphen position", "12345678-1234-1234-1234123456789012-abcdefghijklmnopqrstuv"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, _, ok := parseToken(tc.token)
			if ok {
				t.Errorf("parseToken returned ok for invalid token %q", tc.token)
			}
		})
	}
}

// TestToolAttestationStateThread safety check for state access.
func TestToolAttestationStateThreadSafe(t *testing.T) {
	r := &ToolAttestationRunnable{}

	// These should not race
	done := make(chan struct{})
	go func() {
		for i := 0; i < 100; i++ {
			_ = r.Token()
			_ = r.LossPending()
			_ = r.LastOutcome()
		}
		close(done)
	}()

	for i := 0; i < 100; i++ {
		// P0-3: SetWithdrawalVerified now takes a lossID string.
		// Use an empty string for "not verified" (which will never match a real lossID).
		r.SetWithdrawalVerified("test-loss-id")
		r.SetWithdrawalVerified("")
	}
	<-done
}
