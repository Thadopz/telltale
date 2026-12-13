package sandbox

import (
	"errors"
	"os"
	"unsafe"

	"golang.org/x/sys/windows"
)

func removeArtifact(dir *os.Root, id string) error {
	err := dir.Remove(id)
	if !errors.Is(err, os.ErrPermission) {
		return err
	}
	// Some Windows filesystems require clearing the read-only attribute before unlinking.
	if attrErr := clearReadOnlyArtifact(dir, id); attrErr != nil {
		return errors.Join(err, attrErr)
	}
	return dir.Remove(id)
}

func clearReadOnlyArtifact(dir *os.Root, id string) error {
	parent, err := dir.Open(".")
	if err != nil {
		return err
	}
	defer parent.Close()
	name, err := windows.NewNTUnicodeString(id)
	if err != nil {
		return err
	}
	attributes := windows.OBJECT_ATTRIBUTES{
		RootDirectory: windows.Handle(parent.Fd()),
		ObjectName:    name,
	}
	attributes.Length = uint32(unsafe.Sizeof(attributes))
	var handle windows.Handle
	err = windows.NtCreateFile(
		&handle,
		windows.FILE_READ_ATTRIBUTES|windows.FILE_WRITE_ATTRIBUTES,
		&attributes,
		&windows.IO_STATUS_BLOCK{},
		nil,
		0,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		windows.FILE_OPEN,
		windows.FILE_OPEN_REPARSE_POINT|windows.FILE_NON_DIRECTORY_FILE,
		0,
		0,
	)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(handle)
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(handle, &info); err != nil {
		return err
	}
	if info.NumberOfLinks != 1 || info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return os.ErrPermission
	}
	basic := struct {
		CreationTime, LastAccessTime, LastWriteTime, ChangeTime int64
		FileAttributes                                          uint32
		_                                                       uint32
	}{FileAttributes: info.FileAttributes &^ windows.FILE_ATTRIBUTE_READONLY}
	if basic.FileAttributes == 0 {
		basic.FileAttributes = windows.FILE_ATTRIBUTE_NORMAL
	}
	return windows.SetFileInformationByHandle(
		handle, windows.FileBasicInfo, (*byte)(unsafe.Pointer(&basic)), uint32(unsafe.Sizeof(basic)),
	)
}
