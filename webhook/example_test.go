package webhook_test

import (
	"log"
	"net/http"

	"github.com/gecube/glkit/webhook"
)

func Example() {
	rx := webhook.FromFile("/var/run/secrets/webhook/token")
	rx.Logf = log.Printf
	queue := make(chan *webhook.MergeRequestEvent, 100)

	http.Handle("POST /webhook", rx.Handler(func(h *webhook.Hook) error {
		ev, err := h.Parse()
		if err != nil {
			return err
		}
		if mr, ok := ev.(*webhook.MergeRequestEvent); ok && mr.HasNewCommits() {
			// Check project mr.Project.ID, merge request
			// mr.ObjectAttributes.IID after answering.
			select {
			case queue <- mr:
			default:
				log.Printf("queue full, %s dropped", mr.ObjectAttributes.URL)
			}
		}
		// Every other event the token is right for: 204 too.
		return nil
	}))
}
