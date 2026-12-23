// Command medha serves the MEDHA portal.
package main

import (
	"log"
	"net"
	"net/http"
	"os"
	"time"

	"github.com/rajatm91/medha/medha/internal/api"
)

func main() {
	s, err := api.FromEnv(os.Getenv)
	if err != nil {
		log.Fatal(err)
	}
	h, err := api.New(s)
	if err != nil {
		log.Fatal(err)
	}
	defer h.Close()
	addr := net.JoinHostPort(s.Host, s.Port)
	log.Printf("MEDHA on http://%s/benchmarks (store %s)", addr, s.DB)
	// No write timeout: adding a run from a GCS path can take minutes.
	log.Fatal((&http.Server{Addr: addr, Handler: h, ReadHeaderTimeout: 10 * time.Second}).ListenAndServe())
}
