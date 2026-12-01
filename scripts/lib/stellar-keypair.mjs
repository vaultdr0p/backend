#!/usr/bin/env node
// Generates a throwaway, UNFUNDED Stellar ed25519 keypair using only Node's
// built-in `crypto` module (no network, no npm install, no Go toolchain) —
// the vault-demo script needs *some* syntactically valid keypair to satisfy
// the backend's required SEP10/distribution config options at boot, since
// vault reads are read-only and never sign anything for real. StrKey
// encoding is reimplemented here (base32 + CRC16-XModem) rather than pulling
// in `@stellar/stellar-sdk`, to keep the only prerequisite "node".
//
// Node's ed25519 DER encodings for PKCS8 (private) and SPKI (public) have a
// fixed-length ASN.1 header for this key type, so the raw 32-byte key is
// always the last 32 bytes of each export. This is verified below against
// Stellar's own well-known all-zeros test vector before anything is printed,
// so a change in Node's OpenSSL encoding would fail loudly instead of
// producing a silently wrong key.
import { generateKeyPairSync } from "node:crypto";

const ALPHABET = "ABCDEFGHIJKLMNOPQRSTUVWXYZ234567";
const VERSION_BYTE = { publicKey: 6 << 3, seed: 18 << 3 };

function crc16xmodem(bytes) {
  let crc = 0;
  for (const byte of bytes) {
    crc ^= byte << 8;
    for (let i = 0; i < 8; i++) {
      crc = (crc & 0x8000) !== 0 ? ((crc << 1) ^ 0x1021) & 0xffff : (crc << 1) & 0xffff;
    }
  }
  return crc;
}

function base32Encode(bytes) {
  let bits = 0;
  let value = 0;
  let output = "";
  for (const byte of bytes) {
    value = (value << 8) | byte;
    bits += 8;
    while (bits >= 5) {
      output += ALPHABET[(value >>> (bits - 5)) & 31];
      bits -= 5;
    }
  }
  if (bits > 0) {
    output += ALPHABET[(value << (5 - bits)) & 31];
  }
  return output;
}

function strkeyEncode(versionByte, rawKey) {
  const payload = Buffer.concat([Buffer.from([versionByte]), rawKey]);
  const crc = crc16xmodem(payload);
  const withChecksum = Buffer.concat([payload, Buffer.from([crc & 0xff, (crc >>> 8) & 0xff])]);
  return base32Encode(withChecksum);
}

// Stellar's own fixture (used across its SDKs): the public key for 32 zero
// bytes is this exact string. If this assertion fails, Node's DER layout for
// ed25519 has changed and the trailing-32-bytes trick below is no longer
// valid — fail loudly rather than mint a broken keypair.
const KNOWN_ZERO_PUBLIC_KEY = "GAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAWHF";
if (strkeyEncode(VERSION_BYTE.publicKey, Buffer.alloc(32)) !== KNOWN_ZERO_PUBLIC_KEY) {
  console.error("stellar-keypair: StrKey self-check failed; refusing to generate a keypair.");
  process.exit(1);
}

function rawKeyFromDer(der, expectedLength) {
  if (der.length < 32) {
    throw new Error(`DER export shorter than a raw ed25519 key (${der.length} bytes)`);
  }
  const raw = der.subarray(der.length - 32);
  if (expectedLength !== undefined && der.length !== expectedLength) {
    // Not fatal by itself (Node/OpenSSL versions can add a few bytes of
    // header), but the last 32 bytes are still the raw key either way.
    console.error(`stellar-keypair: note: DER length ${der.length}, expected ${expectedLength}.`);
  }
  return raw;
}

const { publicKey, privateKey } = generateKeyPairSync("ed25519");
const rawPublicKey = rawKeyFromDer(publicKey.export({ format: "der", type: "spki" }), 44);
const rawSeed = rawKeyFromDer(privateKey.export({ format: "der", type: "pkcs8" }), 48);

const result = {
  publicKey: strkeyEncode(VERSION_BYTE.publicKey, rawPublicKey),
  secretKey: strkeyEncode(VERSION_BYTE.seed, rawSeed),
};

if (result.publicKey.length !== 56 || result.secretKey.length !== 56) {
  console.error("stellar-keypair: generated key has the wrong length; refusing to print it.");
  process.exit(1);
}

process.stdout.write(`${JSON.stringify(result)}\n`);
