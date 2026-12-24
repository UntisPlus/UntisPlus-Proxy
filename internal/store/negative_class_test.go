package store

import (
	"path/filepath"
	"testing"
)

func TestNegativeClassIDNeverPersists(t *testing.T) {
	st := openTestStore(t)
	if err := st.UpsertSchool("testschool"); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveLoginCredential("testschool", "sentinel", "JBSWY3DPEHPK3PXPJBSWY3DPEHPK3PXP", ""); err != nil {
		t.Fatal(err)
	}
	u := &User{Username: "sentinel", School: "testschool", PersonType: 5, PersonID: 42,
		ClassID: -1, ClassName: "ghost"}
	if err := st.UpsertLoginUser(u); err != nil {
		t.Fatal(err)
	}
	got, err := st.GetUser("sentinel")
	if err != nil || got == nil || got.ClassID != 0 || got.ClassName != "" {
		t.Fatalf("stored user = %+v (%v), want class 0 and empty name", got, err)
	}
}

func TestOpenNormalizesLegacyNegativeClassIDs(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy.db")
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.Exec(`INSERT INTO users (username,password,method,person_id,person_type,class_id,class_name,created_at,last_seen,school,admin)
		VALUES ('old-sentinel','key','key',42,5,-1,'ghost',1,1,'testschool',0)`); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	u, err := reopened.GetUser("old-sentinel")
	if err != nil || u == nil || u.ClassID != 0 || u.ClassName != "" {
		t.Fatalf("legacy row = %+v (%v), want normalized class 0", u, err)
	}
}
