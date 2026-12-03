"""Text rules ported from the Go loop, so both engines nudge on the same
replies. Each function matches its Go original rune for rune."""

import re

# unicode.IsSpace, the White_Space property. Listed out because str.isspace
# also counts U+001C to U+001F and follows Python's Unicode version.
_GO_SPACES = "\t\n\v\f\r \x85\xa0        " "        　"
_GO_SPACE_RUN = re.compile("[" + re.escape(_GO_SPACES) + "]+")

# markdownBold in backend/assistant/grounding.go. strings.Replacer and re.sub
# both replace left to right without overlapping matches.
_MARKDOWN_BOLD = re.compile(r"\*\*|__")

# markdownItalic. RE2's \S is ASCII, everything but [\t\n\f\r ], so it matches
# \v and Unicode spaces where Python's \S would not.
_RE2_NON_SPACE = r"[^\t\n\f\r ]"
_MARKDOWN_ITALIC = re.compile(rf"\*({_RE2_NON_SPACE}(?:[^*]*{_RE2_NON_SPACE})?)\*")


def _is_word_byte(ch: str) -> bool:
    # Go tests the byte beside the marker. Every byte of a non-ASCII rune is
    # 0x80 or above, so testing the whole rune gives the same answer.
    return ch == "_" or "0" <= ch <= "9" or "a" <= ch <= "z" or "A" <= ch <= "Z"


def _strip_italics(text: str) -> str:
    """Remove *word* markers that sit on word boundaries, so a title like
    M*A*S*H survives. Ports stripItalics in backend/assistant/grounding.go."""
    parts: list[str] = []
    last = 0
    for match in _MARKDOWN_ITALIC.finditer(text):
        start, end = match.span()
        if (start > 0 and _is_word_byte(text[start - 1])) or (
            end < len(text) and _is_word_byte(text[end])
        ):
            continue
        parts.append(text[last:start])
        parts.append(match.group(1))
        last = end
    parts.append(text[last:])
    return "".join(parts)


def clean_text(text: str, limit: int) -> str:
    """Drop bold and italic markers and control characters, collapse
    whitespace, and cut the text to limit code points, the last one an
    ellipsis. limit must be at least 1. Ports cleanText in
    backend/assistant/grounding.go."""
    text = _strip_italics(_MARKDOWN_BOLD.sub("", text))
    kept: list[str] = []
    for ch in text:
        if ch == "\n" or ch == "\t":
            kept.append(" ")
        elif ch >= "\x20" and ch != "\x7f":
            kept.append(ch)
    text = " ".join(field for field in _GO_SPACE_RUN.split("".join(kept)) if field)
    if len(text) > limit:
        text = text[: limit - 1].strip(_GO_SPACES) + "…"
    return text


def _lower_rune(ch: str) -> str:
    lowered = ch.lower()
    # str.lower applies the full case mapping, which turns U+0130 into "i"
    # plus a combining dot. Go's unicode.ToLower uses the simple mapping, the
    # first code point.
    return lowered[0] if len(lowered) > 1 else lowered


def _is_word_rune(ch: str) -> bool:
    # isalpha covers Lu, Ll, Lt, Lm and Lo, as unicode.IsLetter does.
    # isdecimal covers Nd, as unicode.IsDigit does; isdigit and isnumeric
    # would also admit superscripts and other numerals. Python 3.13 ships
    # Unicode 15.1 and Go 1.26 ships 15.0, so only the CJK Extension I
    # ideographs (U+2EBF0 to U+2EE5D) classify differently.
    return ch.isalpha() or ch.isdecimal() or ch == "_"


def normalized_words(text: str) -> list[str]:
    """Lowercase text and split it on every rune that is not a Unicode letter,
    digit or underscore. Ports normalizedWords in backend/assistant/guard.go."""
    words: list[str] = []
    current: list[str] = []
    for ch in text:
        lowered = _lower_rune(ch)
        if _is_word_rune(lowered):
            current.append(lowered)
        elif current:
            words.append("".join(current))
            current = []
    if current:
        words.append("".join(current))
    return words


def is_question_or_decline(text: str, max_chars: int) -> bool:
    """Report whether a reply sent before any tool ran is a short clarifying
    question or the off-topic decline the prompt asks for. max_chars counts
    code points, as Go counts runes. Ports isQuestionOrDecline in
    backend/assistant/agent.go."""
    if len(text) > max_chars:
        return False
    if "?" in text:
        return True
    words = " " + " ".join(normalized_words(text)) + " "
    return " only help " in words or " something to watch " in words
