package sql

import (
	"embed"
)

//go:embed schema/*.sql
//go:embed layout/*.yaml
//go:embed erasure/*.yaml
//go:embed seeds/demo/*.sql
//go:embed seeds/demo/postgres/*.sql
//go:embed seeds/static/*.sql
//go:embed clickhouse/*.sql
//go:embed all:migrations
//go:embed all:clickhouse/migrations
//go:embed prechecks
var Content embed.FS
