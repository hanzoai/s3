package filer

import (
	"bytes"
	"time"

	"hanzo.ai/s3/s3/glog"
	"hanzo.ai/s3/s3/pb/filer_pb"
	"hanzo.ai/s3/s3/util"
)

// onMetadataChangeEvent is triggered after filer processed change events from local or remote filers
func (f *Filer) onMetadataChangeEvent(event *filer_pb.SubscribeMetadataResponse) {
	f.invalidateCacheForMetadataEvent(event)
	f.maybeReloadFilerConfiguration(event)
	f.maybeReloadRemoteStorageConfigurationAndMapping(event)
	f.onBucketEvents(event)
	f.onEmptyFolderCleanupEvents(event)
}

// invalidateCacheForMetadataEvent keeps the local coherentEntryCache,
// knownDirs, and bucketMutationGen synchronized with metadata mutations
// replicated from peer filers. Without this invalidation, a hot entry cached
// in entryCache before a peer update would remain stale indefinitely even
// after ReplayWithTracker persisted the newer entry into f.Store.
func (f *Filer) invalidateCacheForMetadataEvent(event *filer_pb.SubscribeMetadataResponse) {
	if event == nil || event.EventNotification == nil {
		return
	}
	msg := event.EventNotification
	if msg.OldEntry != nil {
		oldPath := util.NewFullPath(event.Directory, msg.OldEntry.Name)
		if f.entryCache != nil {
			f.entryCache.Delete(oldPath)
		}
		if msg.OldEntry.IsDirectory {
			newDir := filer_pb.MetadataEventTargetDirectory(event)
			if msg.NewEntry == nil || !msg.NewEntry.IsDirectory || newDir != event.Directory || msg.NewEntry.Name != msg.OldEntry.Name {
				f.invalidateKnownDirs()
			}
		}
	}
	if msg.NewEntry != nil {
		newDir := filer_pb.MetadataEventTargetDirectory(event)
		newPath := util.NewFullPath(newDir, msg.NewEntry.Name)
		if f.entryCache != nil {
			f.entryCache.Delete(newPath)
		}
		if msg.NewEntry.IsDirectory {
			f.markKnownDir(string(newPath))
			if newDir == f.DirBucketsPath {
				BumpBucketMutationGen()
			}
		}
	}
}

func (f *Filer) onBucketEvents(event *filer_pb.SubscribeMetadataResponse) {
	message := event.EventNotification
	oldDir := event.Directory
	newDir := filer_pb.MetadataEventTargetDirectory(event)

	if filer_pb.IsCreate(event) {
		if newDir == f.DirBucketsPath && message.NewEntry.IsDirectory {
			f.Store.OnBucketCreation(message.NewEntry.Name)
		}
	}
	if filer_pb.IsDelete(event) {
		if oldDir == f.DirBucketsPath && message.OldEntry.IsDirectory {
			f.Store.OnBucketDeletion(message.OldEntry.Name)
		}
	}
	if filer_pb.IsRename(event) {
		if oldDir == f.DirBucketsPath && message.OldEntry.IsDirectory {
			f.Store.OnBucketDeletion(message.OldEntry.Name)
		}
		if newDir == f.DirBucketsPath && message.NewEntry.IsDirectory {
			f.Store.OnBucketCreation(message.NewEntry.Name)
		}
	}
}

// onEmptyFolderCleanupEvents handles create/delete events for empty folder cleanup
func (f *Filer) onEmptyFolderCleanupEvents(event *filer_pb.SubscribeMetadataResponse) {
	if f.EmptyFolderCleaner == nil || !f.EmptyFolderCleaner.IsEnabled() {
		return
	}

	message := event.EventNotification
	directory := event.Directory
	eventTime := time.Unix(0, event.TsNs)

	// Handle delete events - trigger folder cleanup check
	if filer_pb.IsDelete(event) && message.OldEntry != nil {
		f.EmptyFolderCleaner.OnDeleteEvent(directory, message.OldEntry.Name, message.OldEntry.IsDirectory, eventTime)
	}

	// Handle create events - cancel pending cleanup for the folder
	if filer_pb.IsCreate(event) && message.NewEntry != nil {
		f.EmptyFolderCleaner.OnCreateEvent(directory, message.NewEntry.Name, message.NewEntry.IsDirectory)
	}

	// Handle rename/move events
	if filer_pb.IsRename(event) {
		// Treat the old location as a delete
		if message.OldEntry != nil {
			f.EmptyFolderCleaner.OnDeleteEvent(directory, message.OldEntry.Name, message.OldEntry.IsDirectory, eventTime)
		}
		// Treat the new location as a create
		if message.NewEntry != nil {
			newDir := message.NewParentPath
			if newDir == "" {
				newDir = directory
			}
			f.EmptyFolderCleaner.OnCreateEvent(newDir, message.NewEntry.Name, message.NewEntry.IsDirectory)
		}
	}
}

func (f *Filer) maybeReloadFilerConfiguration(event *filer_pb.SubscribeMetadataResponse) {
	if !filer_pb.MetadataEventTouchesDirectory(event, DirectoryEtcHanzo) {
		return
	}

	entry := event.EventNotification.NewEntry
	if entry == nil {
		return
	}

	glog.V(0).Infof("procesing %v", event)
	if entry.Name == FilerConfName {
		f.reloadFilerConfiguration(entry)
	}
}

func (f *Filer) readEntry(chunks []*filer_pb.FileChunk, size uint64) ([]byte, error) {
	var buf bytes.Buffer
	err := StreamContent(f.MasterClient, &buf, chunks, 0, int64(size))
	if err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func (f *Filer) reloadFilerConfiguration(entry *filer_pb.Entry) {
	fc := NewFilerConf()
	err := fc.loadFromChunks(f, entry.Content, entry.GetChunks(), FileSize(entry))
	if err != nil {
		glog.Errorf("read filer conf chunks: %v", err)
		return
	}
	f.FilerConf = fc
}

func (f *Filer) LoadFilerConf() {
	fc := NewFilerConf()
	err := util.Retry("loadFilerConf", func() error {
		return fc.loadFromFiler(f)
	})
	if err != nil {
		glog.Errorf("read filer conf: %v", err)
		return
	}
	f.FilerConf = fc
}

// //////////////////////////////////
// load and maintain remote storages
// //////////////////////////////////
func (f *Filer) LoadRemoteStorageConfAndMapping() {
	if err := f.RemoteStorage.LoadRemoteStorageConfigurationsAndMapping(f); err != nil {
		glog.Errorf("read remote conf and mapping: %v", err)
		return
	}
}
func (f *Filer) maybeReloadRemoteStorageConfigurationAndMapping(event *filer_pb.SubscribeMetadataResponse) {
	// FIXME add reloading
}
