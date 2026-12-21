package main

import "github.com/Devterse/TerseWatch/internal/storage"

// The production store and the test fake both satisfy maintenanceStore.
var (
	_ maintenanceStore = (*storage.SQLite)(nil)
	_ maintenanceStore = (*maintStore)(nil)
)
