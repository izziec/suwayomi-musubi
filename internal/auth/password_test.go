package auth

import "testing"

func TestHashAndVerifyPassword(t *testing.T) {
	hash := HashPassword("correct horse battery staple")
	if err := validatePasswordHash(hash); err != nil {
		t.Fatalf("validatePasswordHash: %v", err)
	}

	ok, err := verifyPassword("correct horse battery staple", hash)
	if err != nil || !ok {
		t.Fatalf("verifyPassword(right) = (%v, %v), want (true, nil)", ok, err)
	}

	ok, err = verifyPassword("wrong", hash)
	if err != nil || ok {
		t.Fatalf("verifyPassword(wrong) = (%v, %v), want (false, nil)", ok, err)
	}
}

func TestValidatePasswordHashRejectsMalformed(t *testing.T) {
	for _, bad := range []string{
		"",
		"not-a-hash",
		"$bcrypt$v=19$m=19456,t=2,p=1$c2FsdA$aGFzaA",
		"$argon2id$v=18$m=19456,t=2,p=1$c2FsdA$aGFzaA",
		"$argon2id$v=19$m=0,t=2,p=1$c2FsdA$aGFzaA",
		"$argon2id$v=19$m=19456,t=2,p=1$$aGFzaA",
		"$argon2id$v=19$m=19456,t=2,p=1$!!!$aGFzaA",
	} {
		if err := validatePasswordHash(bad); err == nil {
			t.Errorf("validatePasswordHash(%q) = nil, want error", bad)
		}
	}
}
