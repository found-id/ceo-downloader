// A deliberately slow server (per connection) that supports ranges, for test.sh.
package main

import (
	"bytes"
	"math/rand"
	"net/http"
	"os"
	"time"
)

type slow struct{ *bytes.Reader }

func (s slow) Read(p []byte) (int, error) {
	time.Sleep(50 * time.Millisecond)
	if len(p) > 16<<10 {
		p = p[:16<<10]
	}
	return s.Reader.Read(p)
}

func main() {
	data, err := os.ReadFile(os.Args[1])
	if err != nil {
		data = make([]byte, 40<<20)
		rand.Read(data)
		os.WriteFile(os.Args[1], data, 0644)
	}
	http.ListenAndServe(os.Args[2], http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "f.bin", time.Unix(0, 0), slow{bytes.NewReader(data)})
	}))
}
