package store

import (
	"testing"

	"github.com/andrianbdn/oddk/internal/store/pitr"
)

func TestPITRArchivePolicyUpgrade(t *testing.T) {
	db := preMigration020Schema(t)
	if err := migration024PITR(db); err != nil {
		t.Fatal(err)
	}
	if err := migration025PITRDestinations(db); err != nil {
		t.Fatal(err)
	}
	db.MustExec(`INSERT INTO pitr_streams(name,stream,system_id,timeline,next) VALUES('app','old','99',1,4);
        INSERT INTO pitr_segments(stream,number,filename,digest,remote) VALUES('old',3,'wal','digest','s3://bucket/wal')`)
	if err := migration026PITRArchivePolicy(db); err != nil {
		t.Fatal(err)
	}
	store := pitr.Store{DB: db}
	if st, err := store.Get("app"); err != nil || st.Next != 4 || st.ArchiveIntervalSeconds != 60 {
		t.Fatalf("old stream %+v %v", st, err)
	}
	if seg, err := store.Segment("old", 3); err != nil || !seg.Local || seg.Remote != "s3://bucket/wal" || seg.RemoteExpired {
		t.Fatalf("old segment %+v %v", seg, err)
	}
	if err := store.Enable(pitr.Stream{Name: "another", ID: "new", Timeline: 1}); err != nil {
		t.Fatal(err)
	}
	if st, err := store.Get("another"); err != nil || st.ArchiveIntervalSeconds != 300 {
		t.Fatalf("new stream %+v %v", st, err)
	}
}
