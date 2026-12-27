package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"

	"github.com/arcbjorn/a4s/internal/secretfile"
	"github.com/arcbjorn/a4s/server"
)

// secret hands a file that sops encrypted to a server, and prints the version by which a
// goal names it. The same as the file's sha256sum, so a goal can be written without this.
func (c *cli) secret(args []string) error {
	flags := c.flagSet("secret")
	connection := registerClientFlags(flags)
	file := flags.String("file", "", "file encrypted with sops for the nodes that need it")
	if err := parse(flags, args, "file"); err != nil {
		return err
	}
	if *file == "" {
		return fmt.Errorf("file is required")
	}
	content, err := os.ReadFile(*file)
	if err != nil {
		return fmt.Errorf("read secret file: %w", err)
	}
	// The server checks this as well, but by then a file in plain text has left.
	if err := secretfile.Check(content); err != nil {
		return fmt.Errorf("%s: %w", *file, err)
	}
	client, err := connection.client()
	if err != nil {
		return err
	}
	answer, err := client.do(http.MethodPost, "/v1/secrets", server.SecretFileBody{File: content})
	if err != nil {
		return err
	}
	var stored server.SecretFileBody
	if err := json.Unmarshal(answer, &stored); err != nil {
		return fmt.Errorf("decode answer: %w", err)
	}
	fmt.Fprintln(c.stdout, stored.Version)
	return nil
}
