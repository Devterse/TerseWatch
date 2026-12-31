package main

import "github.com/Devterse/TerseWatch/internal/storage"

// The production store satisfies the small store interfaces of this package.
var (
	_ resultSaver      = (*storage.SQLite)(nil)
	_ maintenanceStore = (*storage.SQLite)(nil)
	_ maintenanceStore = (*maintStore)(nil)
)
