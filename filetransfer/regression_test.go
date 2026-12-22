// Copyright 2026 Ricardo L. Olsen. All rights reserved.
// Use of this source code is governed by a version 3 of the GNU General
// Public License, license that can be found in the LICENSE file.

package filetransfer

import (
	"bytes"
	"errors"
	"testing"
	"time"

	"github.com/riclolsen/go-iecp5/asdu"
)

func TestFileNeedingMoreThan255Sections(t *testing.T) {
	store := NewMemStore()
	want := testData(2000)
	_ = store.Write(100, asdu.FileDisturbanceData, want)
	sender := NewSender(store).SetSectionSize(4) // 500 sections as asked
	receiver := NewReceiver(nil)
	var got []byte
	receiver.SetFileHandler(func(_ Entry, b []byte) { got = b })
	master, _ := wire(asdu.ParamsWide, receiver, sender)

	if err := receiver.RequestFile(master, 1, 100, asdu.FileDisturbanceData); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("received %d octets, want %d", len(got), len(want))
	}
}

func TestRefusedRequestFreesTheReceiver(t *testing.T) {
	receiver := NewReceiver(nil)
	master, outstation := newPair(asdu.ParamsWide)
	var handled error
	master.handler = func(c asdu.Connect, a *asdu.ASDU) error {
		_, handled = receiver.Handle(c, a)
		return nil
	}
	if err := receiver.RequestFile(master, 1, 100, asdu.FileDisturbanceData); err != nil {
		t.Fatal(err)
	}
	if err := asdu.AckFileOrSection(outstation, asdu.CauseOfTransmission{Cause: asdu.FileTransfer}, 1,
		asdu.AckFileOrSectionInfo{Ioa: 100, Nof: asdu.FileDisturbanceData,
			Afq: asdu.AckFileOrSectionQualifier{Action: asdu.AFQNegAckFile,
				Error: asdu.FileErrUnexpectedNameOfFile}}); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(handled, ErrFileNotFound) || receiver.InProgress() {
		t.Errorf("Handle = %v, in progress = %v", handled, receiver.InProgress())
	}
}

func TestDirectoryLargerThanOneASDU(t *testing.T) {
	store := NewMemStore()
	for i := 1; i <= 100; i++ {
		_ = store.Write(asdu.InfoObjAddr(i), asdu.FileDisturbanceData, []byte{1})
	}
	receiver := NewReceiver(nil)
	var lists [][]asdu.DirectoryInfo
	receiver.SetDirectoryHandler(func(_ asdu.CommonAddr, d []asdu.DirectoryInfo) { lists = append(lists, d) })
	master, outstation := wire(asdu.ParamsWide, receiver, NewSender(store))

	if err := receiver.RequestDirectory(master, 1); err != nil {
		t.Fatal(err)
	}
	if len(lists) != 1 || len(lists[0]) != 100 {
		t.Fatalf("got %d listing(s), first of %d entries", len(lists), len(lists[0]))
	}
	if n := outstation.sent[asdu.F_DR_TA_1]; n < 2 {
		t.Errorf("directory sent in %d ASDU(s)", n)
	}
}

func TestDeleteNeedsPermission(t *testing.T) {
	store := NewMemStore()
	_ = store.Write(100, asdu.FileDisturbanceData, []byte{1})
	sender := NewSender(store)
	master, outstation := newPair(asdu.ParamsWide)
	var handled error
	outstation.handler = func(c asdu.Connect, a *asdu.ASDU) error {
		_, handled = sender.Handle(c, a)
		return nil
	}
	del := func() {
		if err := asdu.CallOrSelectFile(master, asdu.CauseOfTransmission{Cause: asdu.FileTransfer}, 1,
			asdu.CallOrSelectFileInfo{Ioa: 100, Nof: asdu.FileDisturbanceData,
				Scq: asdu.SelectAndCallQualifier{Action: asdu.SCQDeleteFile}}); err != nil {
			t.Fatal(err)
		}
	}
	del()
	if _, err := store.Read(100, asdu.FileDisturbanceData); err != nil || !errors.Is(handled, ErrDeleteDisabled) {
		t.Fatalf("delete while disabled: handled %v, file %v", handled, err)
	}
	sender.SetAllowDelete(true)
	del()
	if _, err := store.Read(100, asdu.FileDisturbanceData); !errors.Is(err, ErrFileNotFound) {
		t.Errorf("file still there: %v", err)
	}
}

// A section with more segments than a session's send buffer holds.
func TestSectionLargerThanTheSendBuffer(t *testing.T) {
	store := NewMemStore()
	want := testData(120_000)
	_ = store.Write(100, asdu.FileDisturbanceData, want)
	receiver := NewReceiver(nil)
	done := make(chan []byte, 1)
	receiver.SetFileHandler(func(_ Entry, b []byte) { done <- b })
	cli, stop := startPair(t, NewSender(store).SetSectionSize(len(want)), receiver)
	defer stop()

	if err := receiver.RequestFile(cli, 1, 100, asdu.FileDisturbanceData); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-done:
		if !bytes.Equal(got, want) {
			t.Fatalf("received %d octets, want %d", len(got), len(want))
		}
	case <-time.After(30 * time.Second):
		t.Fatal("transfer did not complete")
	}
}
