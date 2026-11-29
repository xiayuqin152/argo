// How many tokens a browser command's output costs an Agent, for the browser
// efficiency e2e scripts. The weights per character class were fitted to a real
// provider's input_tokens growth over one long session (R² .996); the harness's
// own count (bytes / 4) is not a tokenizer.
export const estTokens = (text) => {
  let n = 0;
  for (const ch of text) {
    const o = ch.codePointAt(0);
    if ((o >= 0x4e00 && o <= 0x9fff) || (o >= 0x3000 && o <= 0x303f) || (o >= 0xff00 && o <= 0xffef)) n += 0.931;
    else if (o < 128 && /[0-9A-Za-z]/.test(ch)) n += 0.255;
    else if (ch === ' ' || ch === '\n' || ch === '\t') n += 0.147;
    else if (o < 128) n += 0.443;
    else n += 2.728;
  }
  return n;
};

// The measured session kept an output in the context for a median of 105 model
// calls (until the next compaction) and read about 210k tokens of cache per call.
export const HOLD = 105;
export const CALL = 2.1e5;
export const cost = (tokens, calls) => Math.round(tokens * HOLD + calls * CALL);
