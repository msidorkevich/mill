package storetest

import "github.com/msidorkevich/mill/internal/store"

// UseTemplate makes store.Open start every missing database of this test binary from a copy
// of one migrated database, instead of running all migrations each time. Call it from TestMain,
// before m.Run: it holds for the whole process and cannot be switched off. Databases that
// already exist are opened as before.
func UseTemplate() { store.UseTestTemplate() }
