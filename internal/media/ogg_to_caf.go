package media

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
)

// CoreAudio CAF channel layout tags (Apple CoreAudioTypes.h).
const (
	cafChannelLayoutMono   uint32 = (100 << 16) | 1
	cafChannelLayoutStereo uint32 = (101 << 16) | 2
	cafChannelLayoutBase   uint32 = 0xFFFF << 16
)

// opusConfigFrameSamples maps RFC 6716 §3.1 Table 2 TOC config (0..31)
// to single-frame duration in 48 kHz samples.
var opusConfigFrameSamples = [32]int{
	// 0..3: SILK-only NB (10, 20, 40, 60 ms)
	480, 960, 1920, 2880,
	// 4..7: SILK-only MB (10, 20, 40, 60 ms)
	480, 960, 1920, 2880,
	// 8..11: SILK-only WB (10, 20, 40, 60 ms)
	480, 960, 1920, 2880,
	// 12..13: Hybrid SWB (10, 20 ms)
	480, 960,
	// 14..15: Hybrid FB (10, 20 ms)
	480, 960,
	// 16..19: CELT-only NB (2.5, 5, 10, 20 ms)
	120, 240, 480, 960,
	// 20..23: CELT-only WB (2.5, 5, 10, 20 ms)
	120, 240, 480, 960,
	// 24..27: CELT-only SWB (2.5, 5, 10, 20 ms)
	120, 240, 480, 960,
	// 28..31: CELT-only FB (2.5, 5, 10, 20 ms)
	120, 240, 480, 960,
}

type opusPacketMeta struct {
	size    int
	samples int
}

// OggOpusToCAF losslessly remuxes an Ogg/Opus byte stream (RFC 3533 / RFC 7845 / RFC 6716)
// into a CoreAudio CAF/Opus container for legacy macOS WebKit playback (SPEC v2.1 §3.4).
// Zero external dependencies or CGO.
func OggOpusToCAF(oggBytes []byte) ([]byte, error) {
	if len(oggBytes) < 27 {
		return nil, fmt.Errorf("ogg_to_caf: input too short (%d bytes)", len(oggBytes))
	}

	var (
		hasHead        bool
		hasTags        bool
		channels       uint8
		preSkip        uint16
		metas          []opusPacketMeta
		payloads       [][]byte
		totalDataBytes int64
		sumFrames      int64
		lastGranulePos int64 = -1
		hasGranule     bool

		curPkt     []byte
		hasOpenPkt bool
		pos        int
	)

	for pos < len(oggBytes) {
		if pos+27 > len(oggBytes) {
			return nil, fmt.Errorf("ogg_to_caf: truncated ogg page header at offset %d", pos)
		}
		if oggBytes[pos] != 'O' || oggBytes[pos+1] != 'g' || oggBytes[pos+2] != 'g' || oggBytes[pos+3] != 'S' {
			return nil, fmt.Errorf("ogg_to_caf: invalid ogg capture pattern at offset %d", pos)
		}
		if oggBytes[pos+4] != 0 {
			return nil, fmt.Errorf("ogg_to_caf: unsupported ogg version %d", oggBytes[pos+4])
		}
		headerType := oggBytes[pos+5]
		granulePos := int64(binary.LittleEndian.Uint64(oggBytes[pos+6 : pos+14]))
		numSegs := int(oggBytes[pos+26])

		segTableStart := pos + 27
		payloadStart := segTableStart + numSegs
		if payloadStart > len(oggBytes) {
			return nil, fmt.Errorf("ogg_to_caf: truncated segment table at offset %d", pos)
		}

		segTable := oggBytes[segTableStart:payloadStart]
		payloadLen := 0
		for _, l := range segTable {
			payloadLen += int(l)
		}
		payloadEnd := payloadStart + payloadLen
		if payloadEnd > len(oggBytes) {
			return nil, fmt.Errorf("ogg_to_caf: truncated ogg page payload at offset %d", pos)
		}

		if (headerType & 0x01) == 0 {
			curPkt = nil
			hasOpenPkt = false
		}

		dataOff := payloadStart
		finishedAudioOnPage := false

		for _, lacing := range segTable {
			segLen := int(lacing)
			if segLen > 0 {
				curPkt = append(curPkt, oggBytes[dataOff:dataOff+segLen]...)
				dataOff += segLen
			}
			hasOpenPkt = true

			if lacing < 255 {
				pktBytes := make([]byte, len(curPkt))
				copy(pktBytes, curPkt)
				curPkt = nil
				hasOpenPkt = false

				switch {
				case !hasHead:
					ch, skip, err := parseOpusHead(pktBytes)
					if err != nil {
						return nil, err
					}
					channels = ch
					preSkip = skip
					hasHead = true
				case !hasTags:
					if len(pktBytes) < 8 || string(pktBytes[:8]) != "OpusTags" {
						return nil, fmt.Errorf("ogg_to_caf: expected OpusTags packet")
					}
					hasTags = true
				default:
					if len(pktBytes) == 0 {
						continue
					}
					samples, err := opusPacketSamples(pktBytes)
					if err != nil {
						return nil, err
					}
					metas = append(metas, opusPacketMeta{
						size:    len(pktBytes),
						samples: samples,
					})
					payloads = append(payloads, pktBytes)
					totalDataBytes += int64(len(pktBytes))
					sumFrames += int64(samples)
					finishedAudioOnPage = true
				}
			}
		}

		if finishedAudioOnPage && granulePos >= 0 {
			lastGranulePos = granulePos
			hasGranule = true
		}

		pos = payloadEnd
	}

	if hasOpenPkt && len(curPkt) > 0 {
		return nil, fmt.Errorf("ogg_to_caf: truncated spanning packet at EOF")
	}
	if !hasHead || !hasTags {
		return nil, fmt.Errorf("ogg_to_caf: missing OpusHead or OpusTags header")
	}
	if len(metas) == 0 {
		return nil, fmt.Errorf("ogg_to_caf: stream contains no Opus audio packets")
	}

	headerPrefix := buildCAFPrefix(channels, preSkip, metas, totalDataBytes, sumFrames, lastGranulePos, hasGranule)
	out := make([]byte, 0, len(headerPrefix)+int(totalDataBytes))
	out = append(out, headerPrefix...)
	for _, p := range payloads {
		out = append(out, p...)
	}
	return out, nil
}

// OggOpusStreamToCAF losslessly remuxes an Ogg/Opus io.Reader into a CoreAudio CAF/Opus byte slice
// entirely in memory with ZERO temporary files on disk (R7 / M7).
func OggOpusStreamToCAF(r io.Reader) (cafBytes []byte, inputBytes int64, err error) {
	if r == nil {
		return nil, 0, fmt.Errorf("ogg_to_caf: reader is required")
	}

	br := bufio.NewReaderSize(r, 64*1024)
	var dataBuf bytes.Buffer

	var (
		hasHead        bool
		hasTags        bool
		channels       uint8
		preSkip        uint16
		metas          []opusPacketMeta
		totalDataBytes int64
		sumFrames      int64
		lastGranulePos int64 = -1
		hasGranule     bool

		curPkt     []byte
		hasOpenPkt bool
		pageHdr    [27]byte
		segTable   [255]byte
		pageBuf    []byte
	)

	for {
		n, rErr := io.ReadFull(br, pageHdr[:])
		inputBytes += int64(n)
		if errors.Is(rErr, io.EOF) && n == 0 {
			break
		}
		if rErr != nil {
			return nil, inputBytes, fmt.Errorf("ogg_to_caf: truncated ogg page header at offset %d: %w", inputBytes-int64(n), rErr)
		}
		if pageHdr[0] != 'O' || pageHdr[1] != 'g' || pageHdr[2] != 'g' || pageHdr[3] != 'S' {
			return nil, inputBytes, fmt.Errorf("ogg_to_caf: invalid ogg capture pattern at offset %d", inputBytes-27)
		}
		if pageHdr[4] != 0 {
			return nil, inputBytes, fmt.Errorf("ogg_to_caf: unsupported ogg version %d", pageHdr[4])
		}
		headerType := pageHdr[5]
		granulePos := int64(binary.LittleEndian.Uint64(pageHdr[6:14]))
		numSegs := int(pageHdr[26])

		if numSegs > 0 {
			sn, sErr := io.ReadFull(br, segTable[:numSegs])
			inputBytes += int64(sn)
			if sErr != nil {
				return nil, inputBytes, fmt.Errorf("ogg_to_caf: truncated segment table: %w", sErr)
			}
		}

		payloadLen := 0
		for i := 0; i < numSegs; i++ {
			payloadLen += int(segTable[i])
		}
		if cap(pageBuf) < payloadLen {
			pageBuf = make([]byte, payloadLen)
		} else {
			pageBuf = pageBuf[:payloadLen]
		}
		if payloadLen > 0 {
			pn, pErr := io.ReadFull(br, pageBuf)
			inputBytes += int64(pn)
			if pErr != nil {
				return nil, inputBytes, fmt.Errorf("ogg_to_caf: truncated ogg page payload: %w", pErr)
			}
		}

		if (headerType & 0x01) == 0 {
			curPkt = curPkt[:0]
			hasOpenPkt = false
		}

		dataOff := 0
		finishedAudioOnPage := false
		for i := 0; i < numSegs; i++ {
			lacing := segTable[i]
			segLen := int(lacing)
			if segLen > 0 {
				curPkt = append(curPkt, pageBuf[dataOff:dataOff+segLen]...)
				dataOff += segLen
			}
			hasOpenPkt = true

			if lacing < 255 {
				switch {
				case !hasHead:
					ch, skip, hErr := parseOpusHead(curPkt)
					if hErr != nil {
						return nil, inputBytes, hErr
					}
					channels = ch
					preSkip = skip
					hasHead = true
				case !hasTags:
					if len(curPkt) < 8 || string(curPkt[:8]) != "OpusTags" {
						return nil, inputBytes, fmt.Errorf("ogg_to_caf: expected OpusTags packet")
					}
					hasTags = true
				default:
					if len(curPkt) > 0 {
						samples, sErr := opusPacketSamples(curPkt)
						if sErr != nil {
							return nil, inputBytes, sErr
						}
						dataBuf.Write(curPkt)
						metas = append(metas, opusPacketMeta{
							size:    len(curPkt),
							samples: samples,
						})
						totalDataBytes += int64(len(curPkt))
						sumFrames += int64(samples)
						finishedAudioOnPage = true
					}
				}
				curPkt = curPkt[:0]
				hasOpenPkt = false
			}
		}

		if finishedAudioOnPage && granulePos >= 0 {
			lastGranulePos = granulePos
			hasGranule = true
		}
	}

	if inputBytes < 27 {
		return nil, inputBytes, fmt.Errorf("ogg_to_caf: input too short (%d bytes)", inputBytes)
	}
	if hasOpenPkt && len(curPkt) > 0 {
		return nil, inputBytes, fmt.Errorf("ogg_to_caf: truncated spanning packet at EOF")
	}
	if !hasHead || !hasTags {
		return nil, inputBytes, fmt.Errorf("ogg_to_caf: missing OpusHead or OpusTags header")
	}
	if len(metas) == 0 {
		return nil, inputBytes, fmt.Errorf("ogg_to_caf: stream contains no Opus audio packets")
	}

	headerPrefix := buildCAFPrefix(channels, preSkip, metas, totalDataBytes, sumFrames, lastGranulePos, hasGranule)
	out := make([]byte, 0, len(headerPrefix)+dataBuf.Len())
	out = append(out, headerPrefix...)
	out = append(out, dataBuf.Bytes()...)
	return out, inputBytes, nil
}

// OggOpusStreamToCAFFile streams an arbitrarily large Ogg/Opus reader (e.g. >32 MiB voice note, M3)
// into a valid CoreAudio CAF/Opus file written to dst without buffering the full Ogg or CAF payload in RAM.
// On success, dst is seeked back to offset 0 and cafSize + total inputBytes read are returned.
func OggOpusStreamToCAFFile(r io.Reader, tempDir string, dst *os.File) (cafSize int64, inputBytes int64, err error) {
	if r == nil || dst == nil {
		return 0, 0, fmt.Errorf("ogg_to_caf: reader and destination file are required")
	}

	dataTmp, err := os.CreateTemp(tempDir, ".cafdata-*.tmp")
	if err != nil {
		return 0, 0, fmt.Errorf("ogg_to_caf: create staging temp file: %w", err)
	}
	dataTmpPath := dataTmp.Name()
	defer func() {
		_ = dataTmp.Close()
		_ = os.Remove(dataTmpPath)
	}()

	br := bufio.NewReaderSize(r, 64*1024)
	dataBW := bufio.NewWriterSize(dataTmp, 64*1024)

	var (
		hasHead        bool
		hasTags        bool
		channels       uint8
		preSkip        uint16
		metas          []opusPacketMeta
		totalDataBytes int64
		sumFrames      int64
		lastGranulePos int64 = -1
		hasGranule     bool

		curPkt     []byte
		hasOpenPkt bool
		pageHdr    [27]byte
		segTable   [255]byte
		pageBuf    []byte
	)

	for {
		n, rErr := io.ReadFull(br, pageHdr[:])
		inputBytes += int64(n)
		if errors.Is(rErr, io.EOF) && n == 0 {
			break
		}
		if rErr != nil {
			return 0, inputBytes, fmt.Errorf("ogg_to_caf: truncated ogg page header at offset %d: %w", inputBytes-int64(n), rErr)
		}
		if pageHdr[0] != 'O' || pageHdr[1] != 'g' || pageHdr[2] != 'g' || pageHdr[3] != 'S' {
			return 0, inputBytes, fmt.Errorf("ogg_to_caf: invalid ogg capture pattern at offset %d", inputBytes-27)
		}
		if pageHdr[4] != 0 {
			return 0, inputBytes, fmt.Errorf("ogg_to_caf: unsupported ogg version %d", pageHdr[4])
		}
		headerType := pageHdr[5]
		granulePos := int64(binary.LittleEndian.Uint64(pageHdr[6:14]))
		numSegs := int(pageHdr[26])

		if numSegs > 0 {
			sn, sErr := io.ReadFull(br, segTable[:numSegs])
			inputBytes += int64(sn)
			if sErr != nil {
				return 0, inputBytes, fmt.Errorf("ogg_to_caf: truncated segment table: %w", sErr)
			}
		}

		payloadLen := 0
		for i := 0; i < numSegs; i++ {
			payloadLen += int(segTable[i])
		}
		if cap(pageBuf) < payloadLen {
			pageBuf = make([]byte, payloadLen)
		} else {
			pageBuf = pageBuf[:payloadLen]
		}
		if payloadLen > 0 {
			pn, pErr := io.ReadFull(br, pageBuf)
			inputBytes += int64(pn)
			if pErr != nil {
				return 0, inputBytes, fmt.Errorf("ogg_to_caf: truncated ogg page payload: %w", pErr)
			}
		}

		if (headerType & 0x01) == 0 {
			curPkt = curPkt[:0]
			hasOpenPkt = false
		}

		dataOff := 0
		finishedAudioOnPage := false
		for i := 0; i < numSegs; i++ {
			lacing := segTable[i]
			segLen := int(lacing)
			if segLen > 0 {
				curPkt = append(curPkt, pageBuf[dataOff:dataOff+segLen]...)
				dataOff += segLen
			}
			hasOpenPkt = true

			if lacing < 255 {
				switch {
				case !hasHead:
					ch, skip, hErr := parseOpusHead(curPkt)
					if hErr != nil {
						return 0, inputBytes, hErr
					}
					channels = ch
					preSkip = skip
					hasHead = true
				case !hasTags:
					if len(curPkt) < 8 || string(curPkt[:8]) != "OpusTags" {
						return 0, inputBytes, fmt.Errorf("ogg_to_caf: expected OpusTags packet")
					}
					hasTags = true
				default:
					if len(curPkt) > 0 {
						samples, sErr := opusPacketSamples(curPkt)
						if sErr != nil {
							return 0, inputBytes, sErr
						}
						if _, wErr := dataBW.Write(curPkt); wErr != nil {
							return 0, inputBytes, fmt.Errorf("ogg_to_caf: stage packet payload: %w", wErr)
						}
						metas = append(metas, opusPacketMeta{
							size:    len(curPkt),
							samples: samples,
						})
						totalDataBytes += int64(len(curPkt))
						sumFrames += int64(samples)
						finishedAudioOnPage = true
					}
				}
				curPkt = curPkt[:0]
				hasOpenPkt = false
			}
		}

		if finishedAudioOnPage && granulePos >= 0 {
			lastGranulePos = granulePos
			hasGranule = true
		}
	}

	if inputBytes < 27 {
		return 0, inputBytes, fmt.Errorf("ogg_to_caf: input too short (%d bytes)", inputBytes)
	}
	if hasOpenPkt && len(curPkt) > 0 {
		return 0, inputBytes, fmt.Errorf("ogg_to_caf: truncated spanning packet at EOF")
	}
	if !hasHead || !hasTags {
		return 0, inputBytes, fmt.Errorf("ogg_to_caf: missing OpusHead or OpusTags header")
	}
	if len(metas) == 0 {
		return 0, inputBytes, fmt.Errorf("ogg_to_caf: stream contains no Opus audio packets")
	}

	if err := dataBW.Flush(); err != nil {
		return 0, inputBytes, fmt.Errorf("ogg_to_caf: flush staged payloads: %w", err)
	}
	if _, err := dataTmp.Seek(0, io.SeekStart); err != nil {
		return 0, inputBytes, fmt.Errorf("ogg_to_caf: rewind staged payloads: %w", err)
	}

	headerPrefix := buildCAFPrefix(channels, preSkip, metas, totalDataBytes, sumFrames, lastGranulePos, hasGranule)
	dstBW := bufio.NewWriterSize(dst, 64*1024)
	if _, err := dstBW.Write(headerPrefix); err != nil {
		return 0, inputBytes, fmt.Errorf("ogg_to_caf: write caf headers: %w", err)
	}
	copied, err := io.Copy(dstBW, dataTmp)
	if err != nil {
		return 0, inputBytes, fmt.Errorf("ogg_to_caf: copy staged payloads: %w", err)
	}
	if copied != totalDataBytes {
		return 0, inputBytes, fmt.Errorf("ogg_to_caf: staged payload size mismatch (copied %d, expected %d)", copied, totalDataBytes)
	}
	if err := dstBW.Flush(); err != nil {
		return 0, inputBytes, fmt.Errorf("ogg_to_caf: flush caf output: %w", err)
	}
	if _, err := dst.Seek(0, io.SeekStart); err != nil {
		return 0, inputBytes, fmt.Errorf("ogg_to_caf: rewind caf output: %w", err)
	}
	return int64(len(headerPrefix)) + totalDataBytes, inputBytes, nil
}

// buildCAFPrefix builds CAF file header + desc + chan + pakt + data chunk header + editCount(0).
// Placing metadata chunks (desc, chan, pakt) before data allows CoreAudio/AVPlayer
// to parse full packet metadata on the initial HTTP Range request without seeking to EOF.
func buildCAFPrefix(
	channels uint8,
	preSkip uint16,
	metas []opusPacketMeta,
	totalDataBytes int64,
	sumFrames int64,
	lastGranulePos int64,
	hasGranule bool,
) []byte {
	uniformFrames := metas[0].samples
	isUniform := true
	for i := 1; i < len(metas); i++ {
		if metas[i].samples != uniformFrames {
			isUniform = false
			break
		}
	}

	var descFramesPerPacket uint32
	if isUniform {
		descFramesPerPacket = uint32(uniformFrames)
	}

	priming := int64(preSkip)
	var validFrames, remainderFrames int64
	if hasGranule && lastGranulePos > 0 {
		effectiveGranule := lastGranulePos
		if effectiveGranule > sumFrames {
			effectiveGranule = sumFrames
		}
		if effectiveGranule > priming {
			validFrames = effectiveGranule - priming
		}
		if rem := sumFrames - priming - validFrames; rem > 0 {
			remainderFrames = rem
		}
	} else {
		if sumFrames > priming {
			validFrames = sumFrames - priming
		}
		remainderFrames = 0
	}

	var paktBuf bytes.Buffer
	paktBuf.Grow(24 + len(metas)*4)
	var paktHdr [24]byte
	binary.BigEndian.PutUint64(paktHdr[0:8], uint64(len(metas)))
	binary.BigEndian.PutUint64(paktHdr[8:16], uint64(validFrames))
	binary.BigEndian.PutUint32(paktHdr[16:20], uint32(priming))
	binary.BigEndian.PutUint32(paktHdr[20:24], uint32(remainderFrames))
	paktBuf.Write(paktHdr[:])

	for _, meta := range metas {
		appendCAFVarInt(&paktBuf, uint64(meta.size))
		if !isUniform {
			appendCAFVarInt(&paktBuf, uint64(meta.samples))
		}
	}

	estimatedPrefix := 8 + (12 + 32) + (12 + 12) + (12 + paktBuf.Len()) + (12 + 4)
	out := bytes.NewBuffer(make([]byte, 0, estimatedPrefix))

	// 1. CAF File Header (8 bytes).
	out.WriteString("caff")
	var fileVerFlags [4]byte
	binary.BigEndian.PutUint16(fileVerFlags[0:2], 1) // mFileVersion = 1
	binary.BigEndian.PutUint16(fileVerFlags[2:4], 0) // mFileFlags = 0
	out.Write(fileVerFlags[:])

	// 2. desc Chunk (Audio Description, 32 bytes body).
	writeCAFChunkHeader(out, "desc", 32)
	var descBody [32]byte
	binary.BigEndian.PutUint64(descBody[0:8], math.Float64bits(48000.0)) // mSampleRate
	copy(descBody[8:12], "opus")                                         // mFormatID
	binary.BigEndian.PutUint32(descBody[12:16], 0)                       // mFormatFlags
	binary.BigEndian.PutUint32(descBody[16:20], 0)                       // mBytesPerPacket (VBR)
	binary.BigEndian.PutUint32(descBody[20:24], descFramesPerPacket)     // mFramesPerPacket
	binary.BigEndian.PutUint32(descBody[24:28], uint32(channels))        // mChannelsPerFrame
	binary.BigEndian.PutUint32(descBody[28:32], 0)                       // mBitsPerChannel
	out.Write(descBody[:])

	// 3. chan Chunk (Channel Layout, 12 bytes body).
	writeCAFChunkHeader(out, "chan", 12)
	var chanBody [12]byte
	var layoutTag uint32
	switch channels {
	case 1:
		layoutTag = cafChannelLayoutMono
	case 2:
		layoutTag = cafChannelLayoutStereo
	default:
		layoutTag = cafChannelLayoutBase | uint32(channels)
	}
	binary.BigEndian.PutUint32(chanBody[0:4], layoutTag)
	binary.BigEndian.PutUint32(chanBody[4:8], 0)  // mChannelBitmap
	binary.BigEndian.PutUint32(chanBody[8:12], 0) // mNumberChannelDescriptions
	out.Write(chanBody[:])

	// 4. pakt Chunk (Packet Table).
	writeCAFChunkHeader(out, "pakt", int64(paktBuf.Len()))
	out.Write(paktBuf.Bytes())

	// 5. data Chunk header + editCount(0).
	writeCAFChunkHeader(out, "data", 4+totalDataBytes)
	var editCount [4]byte
	out.Write(editCount[:])

	return out.Bytes()
}

func parseOpusHead(pkt []byte) (channels uint8, preSkip uint16, err error) {
	if len(pkt) < 19 || string(pkt[:8]) != "OpusHead" {
		return 0, 0, fmt.Errorf("ogg_to_caf: invalid OpusHead packet")
	}
	if (pkt[8] & 0xF0) != 0 {
		return 0, 0, fmt.Errorf("ogg_to_caf: unsupported OpusHead major version %d", pkt[8])
	}
	channels = pkt[9]
	if channels == 0 {
		return 0, 0, fmt.Errorf("ogg_to_caf: invalid OpusHead channel count 0")
	}
	preSkip = binary.LittleEndian.Uint16(pkt[10:12])
	return channels, preSkip, nil
}

func opusPacketSamples(pkt []byte) (int, error) {
	if len(pkt) == 0 {
		return 0, fmt.Errorf("ogg_to_caf: empty opus packet")
	}
	toc := pkt[0]
	cfg := (toc >> 3) & 0x1F
	frameSamples := opusConfigFrameSamples[cfg]
	code := toc & 0x03

	var frameCount int
	switch code {
	case 0:
		frameCount = 1
	case 1, 2:
		frameCount = 2
	case 3:
		if len(pkt) < 2 {
			return 0, fmt.Errorf("ogg_to_caf: truncated code-3 opus packet")
		}
		frameCount = int(pkt[1] & 0x3F)
		if frameCount == 0 || frameCount*frameSamples > 5760 {
			return 0, fmt.Errorf("ogg_to_caf: invalid code-3 opus frame count %d (frameSamples=%d)", frameCount, frameSamples)
		}
	}
	return frameCount * frameSamples, nil
}

func writeCAFChunkHeader(buf *bytes.Buffer, chunkType string, chunkSize int64) {
	buf.WriteString(chunkType)
	var sz [8]byte
	binary.BigEndian.PutUint64(sz[:], uint64(chunkSize))
	buf.Write(sz[:])
}

// appendCAFVarInt encodes a non-negative integer using CAF big-endian 7-bit VLQ format.
func appendCAFVarInt(buf *bytes.Buffer, v uint64) {
	var tmp [10]byte
	n := 0
	tmp[n] = byte(v & 0x7F)
	n++
	v >>= 7
	for v > 0 {
		tmp[n] = byte(v&0x7F) | 0x80
		n++
		v >>= 7
	}
	for i := n - 1; i >= 0; i-- {
		buf.WriteByte(tmp[i])
	}
}
