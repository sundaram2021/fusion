package postgresql

// Database represents the overall database configuration.
type Database struct {
	Name       string      `json:"name"`
	Charset    string      `json:"charset"`
	Collation  string      `json:"collation"`
	Engine     string      `json:"engine"`
	Tables     []Table     `json:"tables"`
	Partitions []Partition `json:"partitions,omitempty"`
	Options    Options     `json:"options,omitempty"`
}

// Table represents a table within the database.
type Table struct {
	Engine      string       `json:"engine,omitempty"`
	Constraints []Constraint `json:"constraints,omitempty"`
	Name        string       `json:"name"`
	Columns     []Column     `json:"columns"`
	Indexes     []Index      `json:"indexes,omitempty"`
	ForeignKeys []ForeignKey `json:"foreign_keys,omitempty" yaml:"foreign_keys"`
}

// Column represents a column in a table.
type Column struct {
	RenamedFrom   string      `json:"renamed_from,omitempty" yaml:"renamed_from,omitempty"`
	Unique        bool        `json:"unique,omitempty"`
	Default       interface{} `json:"default,omitempty"`
	Name          string      `json:"name"`
	Type          string      `json:"type"`
	AutoIncrement bool        `json:"auto_increment,omitempty" yaml:"auto_increment"`
	PrimaryKey    bool        `json:"primary_key,omitempty" yaml:"primary_key"`
	Nullable      bool        `json:"nullable,omitempty"`
}

// Constraint describes a named check expression.
type Constraint struct {
	Name       string `json:"name"`
	Expression string `json:"expression"`
}

// Index represents an index on a table.
type Index struct {
	Name    string   `json:"name"`
	Columns []string `json:"columns"`
	Unique  bool     `json:"unique,omitempty"`
}

// ForeignKey represents a foreign key constraint.
type ForeignKey struct {
	Name       string    `json:"name"`
	Column     string    `json:"column"`
	References Reference `json:"references"`
	OnDelete   string    `json:"on_delete,omitempty" yaml:"on_delete"`
	OnUpdate   string    `json:"on_update,omitempty" yaml:"on_update"`
}

// Reference represents the referenced table and column for foreign keys.
type Reference struct {
	Table  string `json:"table"`
	Column string `json:"column"`
}

// Partition represents partitioning strategy for tables.
type Partition struct {
	Table   string   `json:"table"`
	Type    string   `json:"type"` // e.g., "RANGE"
	Columns []string `json:"columns"`
	Ranges  []Range  `json:"ranges,omitempty"`
}

// Range defines a partition range.
type Range struct {
	Range         string `json:"range"`                                // e.g., "[2024-01-01,2024-04-01)"
	PartitionName string `json:"partition_name" yaml:"partition_name"` // e.g., "p_2024_q1"
}

// Options contains global database options.
type Options struct {
	MaxConnections        int    `json:"max_connections,omitempty" yaml:"max_connections"`                                         // Maximum allowed connections
	SQLMode               string `json:"sql_mode,omitempty" yaml:"sql_mode"`                                                       // SQL mode for stricter validation (leave empty for PostgreSQL)
	Timezone              string `json:"timezone,omitempty"`                                                                       // Timezone setting (optional)
	DefaultIsolationLevel string `json:"default_transaction_isolation_level,omitempty" yaml:"default_transaction_isolation_level"` // Default transaction isolation level (optional)
}
