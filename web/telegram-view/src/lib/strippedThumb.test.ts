import { describe, expect, it } from "vitest";
import { clearStrippedThumbCache, expandStrippedThumbToDataUrl } from "./strippedThumb";

// Exact synthetic sample from gotd/td/telegram/thumbnail/thumbnail_test.go
// [0x01, height=0x0e (14), width=0x28 (40), ...jpegScanData]
const SAMPLE_STRIPPED_BYTES = new Uint8Array([
  0x01, 0x0e, 0x28, 0xa3, 0x9e, 0x05, 0x26, 0x78, 0xa5, 0x03, 0x8e, 0xb4, 0xd2, 0x31, 0x40, 0x06,
  0x7d, 0x85, 0x19, 0xa4, 0xe2, 0x8e, 0x28, 0x00, 0xa2, 0x8a, 0x28, 0x03,
]);

function toBase64(bytes: Uint8Array): string {
  let bin = "";
  for (let i = 0; i < bytes.length; i += 1) {
    bin += String.fromCharCode(bytes[i]);
  }
  return btoa(bin);
}

function fromDataUrl(dataUrl: string): Uint8Array {
  const prefix = "data:image/jpeg;base64,";
  expect(dataUrl.startsWith(prefix)).toBe(true);
  const bin = atob(dataUrl.slice(prefix.length));
  const out = new Uint8Array(bin.length);
  for (let i = 0; i < bin.length; i += 1) {
    out[i] = bin.charCodeAt(i);
  }
  return out;
}

describe("expandStrippedThumbToDataUrl", () => {
  it("expands valid Telegram stripped thumbnail bytes into a valid JPEG data URL with exact SOF0 dimensions and EOI", () => {
    clearStrippedThumbCache();
    const rawBase64 = toBase64(SAMPLE_STRIPPED_BYTES);

    const dataUrl = expandStrippedThumbToDataUrl(rawBase64);
    expect(dataUrl).not.toBeNull();

    const jpeg = fromDataUrl(dataUrl!);
    // Standard Telegram stripped JPEG header is 623 bytes + (len - 3) scan bytes + 2 EOI bytes
    expect(jpeg.length).toBe(623 + (SAMPLE_STRIPPED_BYTES.length - 3) + 2);

    // SOI marker: FF D8 FF E0
    expect(jpeg[0]).toBe(0xff);
    expect(jpeg[1]).toBe(0xd8);
    expect(jpeg[2]).toBe(0xff);
    expect(jpeg[3]).toBe(0xe0);

    // SOF0 marker at offset 158: FF C0 00 11 08 00 <height=0x0e> 00 <width=0x28>
    expect(jpeg[158]).toBe(0xff);
    expect(jpeg[159]).toBe(0xc0);
    expect(jpeg[163]).toBe(0x00);
    expect(jpeg[164]).toBe(0x0e); // height = 14
    expect(jpeg[165]).toBe(0x00);
    expect(jpeg[166]).toBe(0x28); // width = 40

    // Scan payload copied right after 623-byte header
    expect(Array.from(jpeg.slice(623, 623 + 4))).toEqual([0xa3, 0x9e, 0x05, 0x26]);

    // EOI marker at the end: FF D9
    expect(jpeg[jpeg.length - 2]).toBe(0xff);
    expect(jpeg[jpeg.length - 1]).toBe(0xd9);

    // Repeated call hits in-memory cache and returns identical result
    expect(expandStrippedThumbToDataUrl(rawBase64)).toBe(dataUrl);
  });

  it("rejects empty, invalid base64, short payloads, and wrong version byte cleanly", () => {
    clearStrippedThumbCache();
    expect(expandStrippedThumbToDataUrl("")).toBeNull();
    expect(expandStrippedThumbToDataUrl("   ")).toBeNull();
    expect(expandStrippedThumbToDataUrl("!!!not-base64!!!")).toBeNull();
    // Too short (< 3 bytes)
    expect(expandStrippedThumbToDataUrl(toBase64(new Uint8Array([0x01, 0x0e])))).toBeNull();
    // Wrong version byte (must be 0x01)
    expect(
      expandStrippedThumbToDataUrl(toBase64(new Uint8Array([0x02, 0x0e, 0x28, 0xa3]))),
    ).toBeNull();
  });
});
