package proto

import (
	"strings"
	"testing"
	"time"
)

func TestInstancePruneCheckValidate(t *testing.T) {
	if MinorInstancePrune != 21 || MaxMinor < MinorInstancePrune {
		t.Fatalf("minor %d, max %d", MinorInstancePrune, MaxMinor)
	}
	id := "ins_" + strings.Repeat("0", 26)
	ok := func() InstancePruneCheck {
		return InstancePruneCheck{CheckID: "ipc_1", SpaceID: "spc_" + strings.Repeat("0", 26), Instances: []string{id}, RetentionNS: int64(time.Hour)}
	}
	if err := ok().Validate(); err != nil {
		t.Fatal(err)
	}
	for name, edit := range map[string]func(*InstancePruneCheck){
		"no check ID":     func(c *InstancePruneCheck) { c.CheckID = "" },
		"bad space":       func(c *InstancePruneCheck) { c.SpaceID = "x" },
		"no instances":    func(c *InstancePruneCheck) { c.Instances = nil },
		"many instances":  func(c *InstancePruneCheck) { c.Instances = make([]string, InstancePruneMax+1) },
		"bad instance":    func(c *InstancePruneCheck) { c.Instances = []string{id, "../" + id} },
		"no retention":    func(c *InstancePruneCheck) { c.RetentionNS = 0 },
		"short retention": func(c *InstancePruneCheck) { c.RetentionNS = int64(time.Minute) },
	} {
		c := ok()
		edit(&c)
		if c.Validate() == nil {
			t.Errorf("%s accepted", name)
		}
	}
}
