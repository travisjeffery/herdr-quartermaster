package main

import "github.com/travisjeffery/herdr-quartermaster/internal/store/postgres"

func init() { registerStoreReopenHook(postgres.RestoreFloorsHook{}) }
