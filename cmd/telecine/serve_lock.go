package main

import (
	"os"

	"github.com/nklmilojevic/telecine/internal/store"
)

func lockServingDatabase(dbPath string) (*os.File, error) { return store.LockServing(dbPath) }

func servingLockPath(dbPath string) (string, error) { return store.ServingLockPath(dbPath) }
