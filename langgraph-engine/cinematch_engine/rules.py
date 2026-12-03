"""Text rules ported from the Go loop, so both engines nudge on the same
replies. Each function matches its Go original rune for rune."""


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
