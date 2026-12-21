package warning

import "github.com/Devterse/TerseWatch/internal/storage"

// The production store and the test fake both satisfy the narrow Store.
var (
	_ Store = (*storage.SQLite)(nil)
	_ Store = (*fakeStore)(nil)
)
