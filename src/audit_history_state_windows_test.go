package main

import "testing"

func TestRestoreUnknownHistoryStateIsPausedAndOperable(t *testing.T) {
	const data = `{"version":5,"nextTaskId":5,"tasks":[{"id":1,"url":"https://myreadingmanga.info/restore-a/","state":"retry_pending","title":"keep title","detail":"keep history","speedText":"10 MB/s"},{"id":2,"url":"https://myreadingmanga.info/restore-b/","state":"paused"},{"id":3,"url":"https://myreadingmanga.info/restore-c/","state":"done"},{"id":4,"url":"https://myreadingmanga.info/restore-d/","state":"error"}]}`
	state, err := parsePersistedAppState([]byte(data))
	if err != nil {
		t.Fatal(err)
	}
	m := NewManager()
	m.RestoreFromPersistedState(state)
	recovered, ok := m.taskCopy(1)
	if !ok || recovered.State != TaskPaused || recovered.Title != "keep title" || recovered.Detail != "keep history" || recovered.SpeedText != "" {
		t.Fatalf("wrong recovery: %+v", recovered)
	}
	if state.Tasks[0].State != "retry_pending" {
		t.Fatal("restore modified the input history")
	}
	if got := m.Snapshot(); got.Queue != 0 || got.Counts.Paused != 2 || got.Counts.Done != 1 || got.Counts.Error != 1 {
		t.Fatalf("wrong status after restore: queue=%d counts=%+v", got.Queue, got.Counts)
	}
	if !canTaskAction(&recovered, "resume") || !m.Resume(recovered.ID) || m.Snapshot().Queue != 1 {
		t.Fatal("recovered task was not manually resumable")
	}
}
