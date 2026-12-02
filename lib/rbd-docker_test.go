package dockerVolumeRbd

import (
	"strings"
	"testing"

	"github.com/docker/go-plugins-helpers/volume"
)

func TestCreateRejectsInvalidDefaults(t *testing.T) {
	tests := []struct {
		name  string
		size  string
		order string
		want  string
	}{
		{name: "size", size: "invalid", order: "22", want: "VOLUME_SIZE"},
		{name: "order", size: "512", order: "invalid", want: "VOLUME_ORDER"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("VOLUME_SIZE", tt.size)
			t.Setenv("VOLUME_ORDER", tt.order)
			driver := &rbdDriver{}
			err := driver.Create(&volume.CreateRequest{Name: "test"})
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("Create error = %v, want an error mentioning %s", err, tt.want)
			}
		})
	}
}
