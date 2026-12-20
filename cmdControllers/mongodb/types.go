package mongodb

// Database represents the overall database configuration.
type Database struct {
	Name        string       `json:"name"`
	Engine      string       `json:"engine"`
	Collections []Collection `json:"collections"`
	Options     Options      `json:"options,omitempty"`
}

// Collection represents a collection within the database.
type Collection struct {
	Constraints []Constraint `json:"constraints,omitempty"`
	Name        string       `json:"name"`
	Documents   []Document   `json:"documents"`
	Indexes     []Index      `json:"indexes,omitempty"`
	ForeignKeys []ForeignKey `json:"foreign_keys,omitempty" yaml:"foreign_keys"`
}

// Document represents a document structure in a collection.
type Document struct {
	Unique   bool        `json:"unique,omitempty"`
	Field    string      `json:"field"`
	Type     string      `json:"type"`
	Required bool        `json:"required,omitempty"`
	Default  interface{} `json:"default,omitempty"` // Can be any type
}

// Constraint describes a named check expression.
type Constraint struct {
	Name       string `json:"name"`
	Expression string `json:"expression"`
}

// Index represents an index on a collection.
type Index struct {
	Name   string   `json:"name"`
	Fields []string `json:"fields"`
	Unique bool     `json:"unique,omitempty"`
}

// ForeignKey represents a foreign key constraint.
type ForeignKey struct {
	Name       string    `json:"name"`
	Field      string    `json:"field"`
	References Reference `json:"references"`
	OnDelete   string    `json:"on_delete,omitempty" yaml:"on_delete"`
	OnUpdate   string    `json:"on_update,omitempty" yaml:"on_update"`
}

// Reference represents the referenced collection and field for foreign keys.
type Reference struct {
	Collection string `json:"collection"`
	Field      string `json:"field"`
}

// Options contains global database options.
type Options struct {
	MaxConnections    int    `json:"max_connections,omitempty" yaml:"max_connections"`         // Maximum allowed connections
	ReplicaSetName    string `json:"replica_set_name,omitempty" yaml:"replica_set_name"`       // Name of the replica set if applicable (optional)
	WriteConcernLevel string `json:"write_concern_level,omitempty" yaml:"write_concern_level"` // Write concern level (optional)
	ReadConcernLevel  string `json:"read_concern_level,omitempty" yaml:"read_concern_level"`   // Read concern level (optional)
	AuthEnabled       bool   `json:"auth_enabled,omitempty" yaml:"auth_enabled"`               // Authentication setting (optional)
	SSLEnabled        bool   `json:"ssl_enabled,omitempty" yaml:"ssl_enabled"`                 // SSL setting (optional)
}
