package models

import (
	"strings"

	"gorm.io/driver/mysql"
	"gorm.io/gorm"
	"gorm.io/gorm/schema"
)

// The MySQL driver sizes primary keys and index tags, but infers LONGTEXT
// for a string with only uniqueIndex. Oracle MySQL cannot index that type in full.
type mysqlIndexDialect struct {
	*mysql.Dialector
	existingField *schema.Field
	existingType  string
}

func mysqlDialect(dsn string) gorm.Dialector {
	return mysqlIndexDialect{Dialector: mysql.Open(dsn).(*mysql.Dialector)}
}

func inferredUniqueString(f *schema.Field) bool {
	return f.DataType == schema.String && f.Size == 0 && f.TagSettings["TYPE"] == "" && f.TagSettings["UNIQUEINDEX"] != ""
}

func (d mysqlIndexDialect) DataTypeOf(f *schema.Field) string {
	if f == d.existingField {
		return d.existingType
	}
	if inferredUniqueString(f) {
		return "varchar(191)"
	}
	return d.Dialector.DataTypeOf(f)
}

func (d mysqlIndexDialect) migrator(db *gorm.DB) mysql.Migrator {
	m := d.Dialector.Migrator(db).(mysql.Migrator)
	m.Migrator.Config.Dialector = d
	return m
}

func (d mysqlIndexDialect) Migrator(db *gorm.DB) gorm.Migrator {
	if strings.Contains(d.ServerVersion, "MariaDB") { // supports full unique indexes on TEXT
		return d.Dialector.Migrator(db)
	}
	return mysqlIndexMigrator{d.migrator(db)}
}

type mysqlIndexMigrator struct{ mysql.Migrator }

func (m mysqlIndexMigrator) MigrateColumn(value any, field *schema.Field, column gorm.ColumnType) error {
	// An inferred width is for new columns. Keep an existing installation's
	// indexed string type while GORM checks nullability, defaults and uniqueness.
	if inferredUniqueString(field) {
		switch strings.ToLower(column.DatabaseTypeName()) {
		case "char", "varchar", "tinytext", "text", "mediumtext", "longtext":
			if typ, ok := column.ColumnType(); ok {
				tx := m.DB.Session(&gorm.Session{})
				d := mysqlIndexDialect{Dialector: &m.Dialector, existingField: field, existingType: typ}
				tx.Dialector = d
				return d.migrator(tx).MigrateColumn(value, field, column)
			}
		}
	}
	return m.Migrator.MigrateColumn(value, field, column)
}
