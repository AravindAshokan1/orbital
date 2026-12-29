package page

import "github.com/armada/orbital/internal/web/data/layout"

type BulkImport struct {
	layout.Base
	PageTitle  string
	Namespaces []string
	MaxRecords int
	// MaxBytes is the server's request size limit; 0 when unknown.
	MaxBytes int64
	MaxSize  string
}
