package models

import (
	"fmt"

	"ariga.io/atlas-provider-gorm/gormschema"
)

func CreateMigration() error {
	stmts, err := gormschema.New("mysql").Load()
	if err != nil {
		return fmt.Errorf("failed to load gorm schema: %w", err)
	}
	return nil
}
