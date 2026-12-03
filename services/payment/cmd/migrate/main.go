// Command migrate applies the payment database migrations (embedded in the binary) and exits.
// On Kubernetes it runs as a Job before the new version of the service rolls out.
package main

import (
	"os"

	"github.com/huydevct/ticket-booking/pkg/migrate"
	"github.com/huydevct/ticket-booking/services/payment/migrations"
)

func main() { os.Exit(migrate.Main("payment", migrations.FS)) }
