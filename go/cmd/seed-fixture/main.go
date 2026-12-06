// seed-fixture runs an SQL script (a dump from tests/fixtures) against a new SQLite database:
//
//	go run ./cmd/seed-fixture <database file> <script.sql>
package main

import (
	"database/sql"
	"fmt"
	"os"

	_ "modernc.org/sqlite"
)

func main() {
	if len(os.Args) != 3 {
		fmt.Fprintln(os.Stderr, "usage: seed-fixture <database file> <script.sql>")
		os.Exit(2)
	}
	script, err := os.ReadFile(os.Args[2])
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	db, err := sql.Open("sqlite", "file:"+os.Args[1])
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	defer db.Close()
	if _, err := db.Exec(string(script)); err != nil {
		fmt.Fprintln(os.Stderr, "seed-fixture:", err)
		os.Exit(1)
	}
}
