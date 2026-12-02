package webhook

import (
	"fmt"
	"io"
	"math"
	"time"
)

// RunAdmin implements the offline `loki-gateway webhook-queue ...` commands.
// The queue file is locked by a running gateway, so stop it first.
//
//	webhook-queue failed  <queue-path>   list permanently rejected batches
//	webhook-queue requeue <queue-path>   move them back for redelivery (same IDs)
func RunAdmin(args []string, out io.Writer) error {
	if len(args) != 2 || (args[0] != "failed" && args[0] != "requeue") {
		return fmt.Errorf("usage: loki-gateway webhook-queue (failed|requeue) <queue-path>")
	}
	q, err := OpenQueue(args[1], math.MaxInt64, math.MaxInt64)
	if err != nil {
		return err
	}
	defer q.Close()

	switch args[0] {
	case "failed":
		recs, err := q.Failed()
		if err != nil {
			return err
		}
		for _, r := range recs {
			fmt.Fprintf(out, "%s\tfailed_at=%s\tstatus=%d\tbytes=%d\t%s\n",
				r.ID, r.FailedAt.UTC().Format(time.RFC3339), r.Status, len(r.Payload), r.LastError)
		}
		fmt.Fprintf(out, "%d failed batch(es)\n", len(recs))
	case "requeue":
		n, err := q.Requeue()
		if err != nil {
			return err
		}
		fmt.Fprintf(out, "requeued %d batch(es)\n", n)
	}
	return nil
}
