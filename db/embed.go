// Package dbfiles embeds the SQL migrations, so the migrate command carries
// them inside its binary and needs no files on disk in production.
package dbfiles

import "embed"

//go:embed migrations/*.sql
var Migrations embed.FS
