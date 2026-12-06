// Package connections keeps an owner's issuer links honest: it opens the sealed client secret for the code that
// calls the issuer, and re-checks every active link in the background, marking one broken when the issuer rejects it.
package connections

import (
	"errors"
	"fmt"

	"github.com/google/uuid"

	"github.com/Dentsun/allowance/internal/db"
	"github.com/Dentsun/allowance/internal/issuer"
	"github.com/Dentsun/allowance/internal/wallet"
)

// SecretAAD is what a client secret is sealed against: the owner and the issuer name, not the row ID, so the
// binding survives linking a new pair over the same row and a sealed secret copied to another owner's row fails to open.
func SecretAAD(owner uuid.UUID, issuerName string) []byte {
	return []byte(owner.String() + "\n" + issuerName)
}

// Open returns what an issuer call needs for the row. The secret is in the returned value only, which redacts it
// when printed.
func Open(secrets wallet.Keystore, row db.IssuerConnection) (issuer.Connection, error) {
	if row.Status == "removed" {
		return issuer.Connection{}, errors.New("connections: the connection was removed")
	}
	secret, err := secrets.Open(row.SecretEnc, SecretAAD(row.OwnerID, row.Issuer))
	if err != nil {
		return issuer.Connection{}, fmt.Errorf("connections: open the sealed secret: %w", err)
	}
	return issuer.Connection{BaseURL: row.BaseUrl, ClientID: row.ClientID, Secret: string(secret), AccountID: row.IssuerAccountID}, nil
}
