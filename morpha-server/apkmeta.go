package main

import (
	"archive/zip"
	"encoding/binary"
	"errors"
	"io"
	"unicode/utf16"
)

const (
	resStringPoolType       = 0x0001
	resXMLType              = 0x0003
	resXMLStartElementType  = 0x0102
	resStringPoolUTF8Flag   = 1 << 8
	resTypedValueTypeString = 0x03
	maxManifestBytes        = 8 << 20
)

// readAPKPackageName extracts the manifest's package attribute from a built APK.
// Unlike Morphe CLI's report.json (which records the input APK's package name),
// this returns the actual output package name after patches such as GmsCore
// support, Change package name, or Clone app have rewritten AndroidManifest.xml.
func readAPKPackageName(apkPath string) (string, error) {
	zr, err := zip.OpenReader(apkPath)
	if err != nil {
		return "", err
	}
	defer zr.Close()
	for _, f := range zr.File {
		if f.Name != "AndroidManifest.xml" {
			continue
		}
		if f.UncompressedSize64 > maxManifestBytes {
			return "", errors.New("AndroidManifest.xml exceeds size limit")
		}
		rc, err := f.Open()
		if err != nil {
			return "", err
		}
		data, err := io.ReadAll(io.LimitReader(rc, maxManifestBytes+1))
		rc.Close()
		if err != nil {
			return "", err
		}
		if len(data) > maxManifestBytes {
			return "", errors.New("AndroidManifest.xml exceeds size limit")
		}
		return parseAXMLPackageName(data)
	}
	return "", errors.New("AndroidManifest.xml not found in APK")
}

func parseAXMLPackageName(data []byte) (string, error) {
	if len(data) < 8 {
		return "", errors.New("truncated AXML header")
	}
	if binary.LittleEndian.Uint16(data[0:2]) != resXMLType {
		return "", errors.New("not a binary Android XML file")
	}
	headerSize := int(binary.LittleEndian.Uint16(data[2:4]))
	totalSize := int(binary.LittleEndian.Uint32(data[4:8]))
	if headerSize < 8 || headerSize > len(data) {
		return "", errors.New("invalid AXML header size")
	}
	if totalSize > len(data) {
		totalSize = len(data)
	}

	var stringsPool []string
	for pos := headerSize; pos+8 <= totalSize; {
		chunkType := binary.LittleEndian.Uint16(data[pos : pos+2])
		chunkHeaderSize := int(binary.LittleEndian.Uint16(data[pos+2 : pos+4]))
		chunkSize := int(binary.LittleEndian.Uint32(data[pos+4 : pos+8]))
		if chunkHeaderSize < 8 || chunkSize < chunkHeaderSize || pos+chunkSize > totalSize {
			break
		}
		chunk := data[pos : pos+chunkSize]
		switch chunkType {
		case resStringPoolType:
			if pool, err := parseAXMLStringPool(chunk, chunkHeaderSize); err == nil {
				stringsPool = pool
			}
		case resXMLStartElementType:
			if pkg := parseManifestStartElement(chunk, chunkHeaderSize, stringsPool); pkg != "" {
				return pkg, nil
			}
		}
		pos += chunkSize
	}
	return "", errors.New("manifest package attribute not found")
}

func parseAXMLStringPool(chunk []byte, headerSize int) ([]string, error) {
	if headerSize < 28 || len(chunk) < headerSize {
		return nil, errors.New("truncated string pool header")
	}
	stringCount := int(binary.LittleEndian.Uint32(chunk[8:12]))
	flags := binary.LittleEndian.Uint32(chunk[16:20])
	stringsStart := int(binary.LittleEndian.Uint32(chunk[20:24]))
	if stringCount < 0 || stringCount > 1_000_000 || stringsStart < headerSize || stringsStart > len(chunk) {
		return nil, errors.New("invalid string pool bounds")
	}
	offsetsEnd := headerSize + stringCount*4
	if offsetsEnd > len(chunk) {
		return nil, errors.New("string offsets exceed chunk")
	}
	isUTF8 := (flags & resStringPoolUTF8Flag) != 0
	pool := make([]string, stringCount)
	for i := 0; i < stringCount; i++ {
		rel := int(binary.LittleEndian.Uint32(chunk[headerSize+i*4 : headerSize+i*4+4]))
		off := stringsStart + rel
		if off < stringsStart || off >= len(chunk) {
			continue
		}
		if isUTF8 {
			_, n1 := readAXMLLen8(chunk[off:])
			if n1 == 0 || off+n1 >= len(chunk) {
				continue
			}
			byteLen, n2 := readAXMLLen8(chunk[off+n1:])
			start := off + n1 + n2
			if n2 == 0 || start+byteLen > len(chunk) {
				continue
			}
			pool[i] = string(chunk[start : start+byteLen])
		} else {
			charLen, n := readAXMLLen16(chunk[off:])
			start := off + n
			byteLen := charLen * 2
			if n == 0 || start+byteLen > len(chunk) {
				continue
			}
			u16 := make([]uint16, charLen)
			for j := 0; j < charLen; j++ {
				u16[j] = binary.LittleEndian.Uint16(chunk[start+j*2 : start+j*2+2])
			}
			pool[i] = string(utf16.Decode(u16))
		}
	}
	return pool, nil
}

func readAXMLLen8(b []byte) (int, int) {
	if len(b) == 0 {
		return 0, 0
	}
	if b[0]&0x80 == 0 {
		return int(b[0]), 1
	}
	if len(b) < 2 {
		return 0, 0
	}
	return int(b[0]&0x7f)<<8 | int(b[1]), 2
}

func readAXMLLen16(b []byte) (int, int) {
	if len(b) < 2 {
		return 0, 0
	}
	first := binary.LittleEndian.Uint16(b[0:2])
	if first&0x8000 == 0 {
		return int(first), 2
	}
	if len(b) < 4 {
		return 0, 0
	}
	second := binary.LittleEndian.Uint16(b[2:4])
	return int(first&0x7fff)<<16 | int(second), 4
}

func parseManifestStartElement(chunk []byte, headerSize int, pool []string) string {
	// ResXMLTree_attrExt starts immediately after ResXMLTree_node (headerSize bytes) and is at least 20 bytes.
	if len(chunk) < headerSize+20 {
		return ""
	}
	ext := chunk[headerSize:]
	nameIdx := int(int32(binary.LittleEndian.Uint32(ext[4:8])))
	if nameIdx < 0 || nameIdx >= len(pool) || pool[nameIdx] != "manifest" {
		return ""
	}
	attrStart := int(binary.LittleEndian.Uint16(ext[8:10]))
	attrSize := int(binary.LittleEndian.Uint16(ext[10:12]))
	attrCount := int(binary.LittleEndian.Uint16(ext[12:14]))
	if attrSize < 20 || attrCount <= 0 {
		return ""
	}
	for i := 0; i < attrCount; i++ {
		off := attrStart + i*attrSize
		if off < 0 || off+20 > len(ext) {
			break
		}
		attrNS := int32(binary.LittleEndian.Uint32(ext[off : off+4]))
		attrNameIdx := int(int32(binary.LittleEndian.Uint32(ext[off+4 : off+8])))
		if attrNS != -1 || attrNameIdx < 0 || attrNameIdx >= len(pool) || pool[attrNameIdx] != "package" {
			continue
		}
		rawValIdx := int(int32(binary.LittleEndian.Uint32(ext[off+8 : off+12])))
		if rawValIdx >= 0 && rawValIdx < len(pool) && pool[rawValIdx] != "" {
			return pool[rawValIdx]
		}
		dataType := ext[off+15]
		dataIdx := int(int32(binary.LittleEndian.Uint32(ext[off+16 : off+20])))
		if dataType == resTypedValueTypeString && dataIdx >= 0 && dataIdx < len(pool) {
			return pool[dataIdx]
		}
	}
	return ""
}
