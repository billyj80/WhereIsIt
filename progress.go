package main

import (
	"io"
	"net/http"
	"sync"
)

// Progress of running exports and imports, keyed by an ID chosen by the page.
// It is kept in memory: the database connection is busy while they run.
var jobs sync.Map

type jobState struct {
	Stage   string `json:"stage"`
	Percent int    `json:"percent"` // -1 when the step cannot be measured
}

type reportFunc func(stage string, percent int)

// trackJob returns a reporter for this request and a function that forgets it.
func trackJob(r *http.Request) (reportFunc, func()) {
	id := r.URL.Query().Get("job")
	if id == "" {
		return func(string, int) {}, func() {}
	}
	return func(stage string, percent int) { jobs.Store(id, jobState{stage, percent}) },
		func() { jobs.Delete(id) }
}

func handleDatabaseProgress(w http.ResponseWriter, r *http.Request) {
	state := jobState{Percent: -1}
	if v, ok := jobs.Load(r.URL.Query().Get("job")); ok {
		state = v.(jobState)
	}
	jsonOut(w, state)
}

// progressReader reports how much of a known number of bytes has been read.
type progressReader struct {
	r           io.Reader
	done, total int64
	stage       string
	report      reportFunc
}

func (p *progressReader) Read(b []byte) (int, error) {
	n, err := p.r.Read(b)
	p.done += int64(n)
	if p.total > 0 {
		p.report(p.stage, int(min(p.done*100/p.total, 100)))
	}
	return n, err
}
