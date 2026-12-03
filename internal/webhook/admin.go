package webhook

import (
	"flag"
	"fmt"
	"io"
	"os"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/orvice/loki-gateway/internal/config"
)

const adminUsage = `usage: loki-gateway webhook-queue (failed|requeue) [flags] [queue-path]

  failed    list permanently rejected batches
  requeue   move rejected batches back for redelivery (same delivery IDs),
            as many as fit in the pending byte budget; the rest stay failed.
            Batches that fit the budget but not the room left now can be
            replayed by rerunning once the gateway drains; batches larger
            than the whole budget are reported with the capacity they need

flags:
  --config <file>            service config to read webhook.queue.* from
                             (default $BUTTERFLY_CONFIG_FILE_PATH)
  --max-pending-bytes <n>    pending budget for requeue; overrides the config

queue-path defaults to webhook.queue.path from the config. Stop the gateway
first: it holds the queue file lock.`

// RunAdmin implements the offline `loki-gateway webhook-queue ...` commands.
func RunAdmin(args []string, out io.Writer) error {
	if len(args) == 0 || (args[0] != "failed" && args[0] != "requeue") {
		return fmt.Errorf("%s", adminUsage)
	}
	cmd := args[0]

	fs := flag.NewFlagSet("webhook-queue "+cmd, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	configPath := fs.String("config", os.Getenv("BUTTERFLY_CONFIG_FILE_PATH"), "")
	maxPending := fs.Int64("max-pending-bytes", 0, "")
	if err := fs.Parse(args[1:]); err != nil {
		return fmt.Errorf("%v\n%s", err, adminUsage)
	}
	if fs.NArg() > 1 {
		return fmt.Errorf("%s", adminUsage)
	}

	queuePath := fs.Arg(0)
	capacity := *maxPending
	if (queuePath == "" || (capacity == 0 && cmd == "requeue")) && *configPath != "" {
		wc, err := loadWebhookConfig(*configPath)
		if err != nil {
			return err
		}
		if queuePath == "" {
			queuePath = wc.Queue.Path
		}
		if capacity == 0 {
			capacity = wc.Queue.MaxPendingBytes
			if capacity == 0 {
				capacity = config.DefaultWebhookMaxPendingBytes
			}
		}
	}
	if queuePath == "" {
		return fmt.Errorf("no queue path: pass it as an argument or set webhook.queue.path via --config\n%s", adminUsage)
	}
	if cmd == "requeue" && capacity <= 0 {
		// Never fall back to "unlimited": that would let a replay exceed the
		// configured budget the running gateway enforces.
		return fmt.Errorf("requeue needs the pending budget: pass --config or --max-pending-bytes\n%s", adminUsage)
	}
	if cmd == "failed" {
		capacity = 1 // unused for listing
	}

	q, err := OpenQueue(queuePath, capacity, 0)
	if err != nil {
		return err
	}
	defer q.Close()

	switch cmd {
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
		_, pendingBytes, _, _ := q.Stats()
		res, err := q.Requeue()
		if err != nil {
			return err
		}
		fmt.Fprintf(out, "requeued %d batch(es); %d remain failed\n", res.Moved, res.Remaining)
		if res.Deferred > 0 {
			fmt.Fprintf(out, "  %d batch(es) fit the pending capacity of %d bytes but not the room left right now (%d bytes free); rerun after the gateway drains the queue\n",
				res.Deferred, capacity, max(capacity-pendingBytes, 0))
		}
		if res.Oversized > 0 {
			return fmt.Errorf("%d failed batch(es) are larger than the whole pending capacity of %d bytes and can never be requeued; raise webhook.queue.max_pending_bytes (or --max-pending-bytes) to at least %d bytes",
				res.Oversized, capacity, res.MinCapacity)
		}
	}
	return nil
}

func loadWebhookConfig(path string) (config.WebhookConfig, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return config.WebhookConfig{}, fmt.Errorf("read config %s: %w", path, err)
	}
	var doc struct {
		Webhook config.WebhookConfig `yaml:"webhook"`
	}
	if err := yaml.Unmarshal(b, &doc); err != nil {
		return config.WebhookConfig{}, fmt.Errorf("parse config %s: %w", path, err)
	}
	return doc.Webhook, nil
}
