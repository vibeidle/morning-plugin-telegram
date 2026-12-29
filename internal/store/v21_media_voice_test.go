package store_test

import (
	"bytes"
	"context"
	"testing"

	"github.com/vibeidle/morning-plugin-telegram/internal/store"
)

func TestUpdateMediaFileReferenceSiblingHealingAndNamespaceIsolation(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, ":memory:")
	if err != nil {
		t.Fatalf("Open store: %v", err)
	}
	defer func() { _ = st.Close() }()

	// Use the same numeric TGFileID (700) for both a document family and a photo family
	// to verify namespace isolation between tg:doc:700* and tg:photo:700*.
	docMain, err := st.UpsertMediaAsset(ctx, store.MediaAssetRecord{
		FileID:        "file_doc_main",
		SourceKey:     "tg:doc:700",
		Kind:          "voice",
		TGFileID:      700,
		TGAccessHash:  111,
		FileReference: []byte("old-doc-ref"),
	})
	if err != nil {
		t.Fatalf("Upsert docMain: %v", err)
	}
	docThumb, err := st.UpsertMediaAsset(ctx, store.MediaAssetRecord{
		FileID:        "file_doc_thumb",
		SourceKey:     "tg:doc:700:thumb:m",
		Kind:          "thumb",
		TGFileID:      700,
		TGAccessHash:  111,
		FileReference: []byte("old-doc-ref"),
	})
	if err != nil {
		t.Fatalf("Upsert docThumb: %v", err)
	}
	docCaf, err := st.UpsertMediaAsset(ctx, store.MediaAssetRecord{
		FileID:        "file_doc_caf",
		SourceKey:     "tg:doc:700:caf",
		Kind:          "voice_caf",
		TGFileID:      700,
		TGAccessHash:  111,
		FileReference: []byte("old-doc-ref"),
	})
	if err != nil {
		t.Fatalf("Upsert docCaf: %v", err)
	}
	photoFull, err := st.UpsertMediaAsset(ctx, store.MediaAssetRecord{
		FileID:        "file_photo_y",
		SourceKey:     "tg:photo:700:y",
		Kind:          "image",
		TGFileID:      700,
		TGAccessHash:  222,
		FileReference: []byte("old-photo-ref"),
	})
	if err != nil {
		t.Fatalf("Upsert photoFull: %v", err)
	}
	photoMed, err := st.UpsertMediaAsset(ctx, store.MediaAssetRecord{
		FileID:        "file_photo_x",
		SourceKey:     "tg:photo:700:x",
		Kind:          "thumb",
		TGFileID:      700,
		TGAccessHash:  222,
		FileReference: []byte("old-photo-ref"),
	})
	if err != nil {
		t.Fatalf("Upsert photoMed: %v", err)
	}

	// 1. Refresh docMain -> heals docMain + docThumb + docCaf, MUST NOT touch photoFull/photoMed.
	newDocRef := []byte("fresh-doc-ref-v2")
	if err := st.UpdateMediaFileReference(ctx, docMain.FileID, 700, newDocRef, 999001); err != nil {
		t.Fatalf("UpdateMediaFileReference(docMain): %v", err)
	}
	for _, fid := range []string{docMain.FileID, docThumb.FileID, docCaf.FileID} {
		got, ok, err := st.GetMediaAssetByFileID(ctx, fid)
		if err != nil || !ok {
			t.Fatalf("GetMediaAssetByFileID(%s) = (%v, %v)", fid, ok, err)
		}
		if !bytes.Equal(got.FileReference, newDocRef) || got.TGAccessHash != 999001 {
			t.Fatalf("doc sibling %s = (ref=%q, hash=%d), want (%q, 999001)", fid, got.FileReference, got.TGAccessHash, newDocRef)
		}
	}
	for _, fid := range []string{photoFull.FileID, photoMed.FileID} {
		got, ok, err := st.GetMediaAssetByFileID(ctx, fid)
		if err != nil || !ok {
			t.Fatalf("GetMediaAssetByFileID(%s) = (%v, %v)", fid, ok, err)
		}
		if !bytes.Equal(got.FileReference, []byte("old-photo-ref")) || got.TGAccessHash != 222 {
			t.Fatalf("photo %s was polluted by doc refresh: ref=%q hash=%d", fid, got.FileReference, got.TGAccessHash)
		}
	}

	// 2. Refresh photoMed -> heals both photoMed and photoFull, MUST NOT touch doc family.
	newPhotoRef := []byte("fresh-photo-ref-v3")
	if err := st.UpdateMediaFileReference(ctx, photoMed.FileID, 700, newPhotoRef, 888002); err != nil {
		t.Fatalf("UpdateMediaFileReference(photoMed): %v", err)
	}
	for _, fid := range []string{photoFull.FileID, photoMed.FileID} {
		got, _, _ := st.GetMediaAssetByFileID(ctx, fid)
		if !bytes.Equal(got.FileReference, newPhotoRef) || got.TGAccessHash != 888002 {
			t.Fatalf("photo sibling %s = (ref=%q, hash=%d), want (%q, 888002)", fid, got.FileReference, got.TGAccessHash, newPhotoRef)
		}
	}
	gotDoc, _, _ := st.GetMediaAssetByFileID(ctx, docMain.FileID)
	if !bytes.Equal(gotDoc.FileReference, newDocRef) || gotDoc.TGAccessHash != 999001 {
		t.Fatalf("docMain was polluted by photo refresh: ref=%q hash=%d", gotDoc.FileReference, gotDoc.TGAccessHash)
	}
}

func TestUpdateMessageMediaThumbIfUnchangedSafetyGuards(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, ":memory:")
	if err != nil {
		t.Fatalf("Open store: %v", err)
	}
	defer func() { _ = st.Close() }()

	sessID := "-100555001"
	origMedia := `[{"url":"media://file_vid1.mp4","type":"video","name":"clip.mp4","mimeType":"video/mp4","size":204800}]`
	withThumb := `[{"url":"media://file_vid1.mp4","type":"video","name":"clip.mp4","mimeType":"video/mp4","size":204800,"thumbnail":"media://file_thumb1.jpg"}]`

	// Seed 3 messages: normal legacy video (msg 10), deleted video (msg 11), edited video (msg 12).
	for _, rec := range []store.MessageRecord{
		{
			SessionID:    sessID,
			MsgID:        10,
			IsChannelBox: true,
			SenderID:     "1001",
			TimestampMS:  1700000000000,
			EditDateMS:   0,
			MsgType:      "video",
			Visible:      true,
			IsDeleted:    false,
			MediaJSON:    origMedia,
		},
		{
			SessionID:    sessID,
			MsgID:        11,
			IsChannelBox: true,
			SenderID:     "1001",
			TimestampMS:  1700000001000,
			EditDateMS:   0,
			MsgType:      "video",
			Visible:      false,
			IsDeleted:    true,
			MediaJSON:    origMedia,
		},
		{
			SessionID:    sessID,
			MsgID:        12,
			IsChannelBox: true,
			SenderID:     "1001",
			TimestampMS:  1700000002000,
			EditDateMS:   1700000099000,
			MsgType:      "video",
			Visible:      true,
			IsDeleted:    false,
			MediaJSON:    origMedia,
		},
	} {
		if _, _, err := st.UpsertMessage(ctx, rec); err != nil {
			t.Fatalf("UpsertMessage(%d): %v", rec.MsgID, err)
		}
	}

	// 1. Deleted video MUST NOT be updated or resurrected.
	if ok, err := st.UpdateMessageMediaThumbIfUnchanged(ctx, sessID, 11, 0, "media://file_vid1.mp4", withThumb); err != nil || ok {
		t.Fatalf("deleted video update = (%v, %v), want (false, nil)", ok, err)
	}
	got11, _, _ := st.GetMessage(ctx, sessID, 11)
	if !got11.IsDeleted || got11.MediaJSON != origMedia {
		t.Fatalf("deleted video was mutated: is_deleted=%v media=%s", got11.IsDeleted, got11.MediaJSON)
	}

	// 2. Edited video with mismatched edit_date_ms MUST NOT be clobbered.
	if ok, err := st.UpdateMessageMediaThumbIfUnchanged(ctx, sessID, 12, 0, "media://file_vid1.mp4", withThumb); err != nil || ok {
		t.Fatalf("stale edit_date_ms update = (%v, %v), want (false, nil)", ok, err)
	}
	got12, _, _ := st.GetMessage(ctx, sessID, 12)
	if got12.MediaJSON != origMedia {
		t.Fatalf("edited video was clobbered: media=%s", got12.MediaJSON)
	}

	// 3. Mismatched expectedMediaURL MUST NOT update.
	if ok, err := st.UpdateMessageMediaThumbIfUnchanged(ctx, sessID, 10, 0, "media://file_other.mp4", withThumb); err != nil || ok {
		t.Fatalf("mismatched URL update = (%v, %v), want (false, nil)", ok, err)
	}

	// 4. Matching legacy non-deleted video updates cleanly.
	if ok, err := st.UpdateMessageMediaThumbIfUnchanged(ctx, sessID, 10, 0, "media://file_vid1.mp4", withThumb); err != nil || !ok {
		t.Fatalf("valid legacy video update = (%v, %v), want (true, nil)", ok, err)
	}
	got10, _, _ := st.GetMessage(ctx, sessID, 10)
	if got10.MediaJSON != withThumb {
		t.Fatalf("msg 10 media_json = %s, want %s", got10.MediaJSON, withThumb)
	}

	// 5. Re-running once thumbnail is populated MUST return false (no overwrite).
	altThumb := `[{"url":"media://file_vid1.mp4","type":"video","name":"clip.mp4","mimeType":"video/mp4","size":204800,"thumbnail":"media://file_thumb_alt.jpg"}]`
	if ok, err := st.UpdateMessageMediaThumbIfUnchanged(ctx, sessID, 10, 0, "media://file_vid1.mp4", altThumb); err != nil || ok {
		t.Fatalf("already-populated video update = (%v, %v), want (false, nil)", ok, err)
	}
}
