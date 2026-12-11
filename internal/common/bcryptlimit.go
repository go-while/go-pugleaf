package common

import (
	"runtime"

	"golang.org/x/crypto/bcrypt"
)

// bcryptSem bounds the bcrypt calls that run at once (web login/register, NNTP AUTHINFO),
// so a flood of logins queues instead of taking every core (Gemini audit H-10, 2026-12-11).
var bcryptSem = make(chan struct{}, max(runtime.NumCPU(), 1))

// BcryptCompare is bcrypt.CompareHashAndPassword behind bcryptSem.
func BcryptCompare(hash, password []byte) error {
	bcryptSem <- struct{}{}
	defer func() { <-bcryptSem }()
	return bcrypt.CompareHashAndPassword(hash, password)
}

// BcryptHash is bcrypt.GenerateFromPassword with bcrypt.DefaultCost behind bcryptSem.
func BcryptHash(password []byte) ([]byte, error) {
	bcryptSem <- struct{}{}
	defer func() { <-bcryptSem }()
	return bcrypt.GenerateFromPassword(password, bcrypt.DefaultCost)
}
