package api

import rv "angelcloud/backend/api/runner/v1"

func VolumeBackupProto(b *VolumeBackup) *rv.VolumeBackup {
	if b == nil {
		return nil
	}
	out := &rv.VolumeBackup{Id: b.ID, ScheduleId: b.ScheduleID, Filename: b.Filename, KeepLast: int32(b.KeepLast), Destination: &rv.BackupDestination{}}
	if d := b.Destination.GoogleDrive; d != nil {
		out.Destination.Provider = &rv.BackupDestination_GoogleDrive{GoogleDrive: &rv.GoogleDriveDestination{ClientId: d.ClientID, ClientSecret: d.ClientSecret, RefreshToken: d.RefreshToken, FolderId: d.FolderID}}
	}
	return out
}
func VolumeBackupFromProto(b *rv.VolumeBackup) *VolumeBackup {
	if b == nil {
		return nil
	}
	out := &VolumeBackup{ID: b.Id, ScheduleID: b.ScheduleId, Filename: b.Filename, KeepLast: int(b.KeepLast)}
	if d := b.GetDestination().GetGoogleDrive(); d != nil {
		out.Destination.GoogleDrive = &GoogleDriveDestination{ClientID: d.ClientId, ClientSecret: d.ClientSecret, RefreshToken: d.RefreshToken, FolderID: d.FolderId}
	}
	return out
}
func VolumeBackupStatusProto(s *VolumeBackupStatus) *rv.VolumeBackupStatus {
	if s == nil {
		return nil
	}
	return &rv.VolumeBackupStatus{Status: s.Status, FileId: s.FileID, Bytes: s.Bytes, Error: s.Error, Archived: s.Archived}
}
func VolumeBackupStatusFromProto(s *rv.VolumeBackupStatus) *VolumeBackupStatus {
	if s == nil {
		return nil
	}
	return &VolumeBackupStatus{Status: s.Status, FileID: s.FileId, Bytes: s.Bytes, Error: s.Error, Archived: s.Archived}
}
