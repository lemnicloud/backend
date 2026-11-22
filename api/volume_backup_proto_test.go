package api

import (
	"reflect"
	"testing"
)

func TestBackupProtocolRoundTrip(t *testing.T) {
	original := &VolumeBackup{ID: "backup", ScheduleID: "schedule", Filename: "archive.tar.zst", KeepLast: 7, Destination: BackupDestination{GoogleDrive: &GoogleDriveDestination{ClientID: "client", ClientSecret: "secret", RefreshToken: "token", FolderID: "folder"}}}
	if got := VolumeBackupFromProto(VolumeBackupProto(original)); !reflect.DeepEqual(original, got) {
		t.Fatalf("round trip = %+v", got)
	}
	result := &VolumeBackupStatus{Status: "succeeded", FileID: "file", Bytes: 123}
	if got := VolumeBackupStatusFromProto(VolumeBackupStatusProto(result)); !reflect.DeepEqual(result, got) {
		t.Fatalf("status = %+v", got)
	}
	if VolumeBackupFromProto(nil) != nil || VolumeBackupProto(nil) != nil || VolumeBackupStatusFromProto(nil) != nil || VolumeBackupStatusProto(nil) != nil {
		t.Fatal("nil compatibility")
	}
}
