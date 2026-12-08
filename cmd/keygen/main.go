// Command keygen prints fresh secrets for one environment, ready to paste
// into a secrets manager or a local .env. Run it once per environment and
// never reuse a key between them.
package main

import (
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"os"
)

func main() {
	for _, name := range []string{"ACCESS_TOKEN_PRIVATE_KEY", "TICKET_SIGNING_PRIVATE_KEY", "FIELD_ENCRYPTION_KEY"} {
		key := make([]byte, 32)
		if _, err := rand.Read(key); err != nil {
			fmt.Fprintln(os.Stderr, "could not read random bytes:", err)
			os.Exit(1)
		}
		fmt.Printf("%s=%s\n", name, base64.StdEncoding.EncodeToString(key))
	}
}
