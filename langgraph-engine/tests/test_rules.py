import pytest

from cinematch_engine.rules import clean_text, is_question_or_decline, normalized_words

# maxUngroundedReply in backend/assistant/agent.go.
MAX_UNGROUNDED_REPLY = 280


@pytest.mark.parametrize(
    "text, want",
    [
        ("", []),
        ("?!  ...", []),
        (
            "Try Inception and Interstellar.",
            ["try", "inception", "and", "interstellar"],
        ),
        ("Se7en, 12 Angry Men", ["se7en", "12", "angry", "men"]),
        ("snake_case stays", ["snake_case", "stays"]),
        ("don't", ["don", "t"]),
        ("Amélie (2001)", ["amélie", "2001"]),
        ("臥虎藏龍 and Parasite", ["臥虎藏龍", "and", "parasite"]),
        ("올드보이", ["올드보이"]),
        # Go lowers rune by rune, so a final capital sigma becomes σ, not ς.
        ("ΟΔΟΣ", ["οδοσ"]),
        # Go's simple mapping lowers U+0130 to a plain i.
        ("İstanbul", ["istanbul"]),
        # Nd digits are kept; superscripts and Roman numerals are not.
        ("٣ films", ["٣", "films"]),
        ("x²y", ["x", "y"]),
        ("Rocky Ⅳ", ["rocky"]),
        # A combining accent is a mark, not a letter, so it splits the word.
        ("Amélie", ["ame", "lie"]),
        ("🎬 film night 🍿", ["film", "night"]),
    ],
)
def test_normalized_words(text, want):
    assert normalized_words(text) == want


@pytest.mark.parametrize(
    "text, want",
    [
        # The cases in TestIsQuestionOrDecline, backend/assistant/agent_test.go.
        ("Do you want a film or a series?", True),
        ("I can only help you choose something to watch.", True),
        ("Sorry, I only help pick films and shows.", True),
        ("Try Inception and Interstellar.", False),
        ("Is it this one? " * 30, False),
        # The decline phrases match whole words, in any case and punctuation.
        ("I ONLY HELP with movies.", True),
        ("Only, help... with films.", True),
        ("Pick Something to Watch tonight.", True),
        ("I can only helpfully suggest Heat.", False),
        ("Try somethings to watch.", False),
        ("", False),
        # Only an ASCII question mark counts.
        ("映画とシリーズのどちらがいいですか？", False),
    ],
)
def test_is_question_or_decline(text, want):
    assert is_question_or_decline(text, MAX_UNGROUNDED_REPLY) is want


@pytest.mark.parametrize(
    "filler, want",
    [
        ("a", True),
        # Two bytes each in UTF-8, one rune each.
        ("é", True),
        # Four bytes in UTF-8, one rune.
        ("🎬", True),
    ],
)
def test_question_at_the_limit_counts_runes(filler, want):
    text = filler * (MAX_UNGROUNDED_REPLY - 1) + "?"
    assert len(text) == MAX_UNGROUNDED_REPLY
    assert is_question_or_decline(text, MAX_UNGROUNDED_REPLY) is want


@pytest.mark.parametrize("filler", ["a", "é", "🎬"])
def test_question_one_rune_over_the_limit(filler):
    text = filler * MAX_UNGROUNDED_REPLY + "?"
    assert is_question_or_decline(text, MAX_UNGROUNDED_REPLY) is False


def test_decline_at_the_limit():
    decline = "I can only help with films."
    text = decline + " " * (MAX_UNGROUNDED_REPLY - len(decline))
    assert is_question_or_decline(text, MAX_UNGROUNDED_REPLY) is True
    assert is_question_or_decline(text + " ", MAX_UNGROUNDED_REPLY) is False


def test_max_chars_comes_from_the_request():
    assert is_question_or_decline("Film or series?", 15) is True
    assert is_question_or_decline("Film or series?", 14) is False


@pytest.mark.parametrize(
    "text, limit, want",
    [
        # TestCleanText in backend/assistant/tools_test.go.
        (
            "like **Parasite** and *Mother*, or M*A*S*H",
            100,
            "like Parasite and Mother, or M*A*S*H",
        ),
        ("  two\nlines\x00 here  ", 100, "two lines here"),
        ("a" * 50, 10, "aaaaaaaaa…"),
        # The rest are what Go's cleanText returns for the same input.
        ("**Parasite**\n\n*Mother*\t(2009)", 100, "Parasite Mother (2009)"),
        ("__Oldboy__ and _Mother_", 100, "Oldboy and _Mother_"),
        ("***Heat***", 100, "Heat"),
        ("***", 100, "*"),
        ("**a**b**", 100, "ab"),
        ("*a**b*", 100, "ab"),
        # Replacer runs once, so the __ it leaves behind stays.
        ("*__**__*", 100, "**"),
        # Italic markers go only on word boundaries, judged on ASCII bytes.
        ("x*y*z", 100, "x*y*z"),
        ("*Heat*s", 100, "*Heat*s"),
        ("a*b* c", 100, "a*b* c"),
        ("_*x*_", 100, "_*x*_"),
        ("(*Heat*)", 100, "(Heat)"),
        ("*_x_*", 100, "_x_"),
        ("é*Heat*", 100, "éHeat"),
        ("*Heat*é", 100, "Heaté"),
        ("*a* *b*", 100, "a b"),
        ("*multi\nline*", 100, "multi line"),
        ("* not italic *", 100, "* not italic *"),
        # RE2's \S matches \v and NBSP, which Python's \S does not.
        ("*\vHeat\v*", 100, "Heat"),
        ("*\u00a0Heat*", 100, "Heat"),
        # Control runes are dropped, except tab and newline, which become
        # spaces.
        ("line\r\nbreak", 100, "line break"),
        ("del\x7fete", 100, "delete"),
        ("\x1cfile\x1dsep", 100, "filesep"),
        # Fields splits on unicode.IsSpace and nothing else.
        ("a\u2003b\u3000c\u0085d", 100, "a b c d"),
        ("\u3000 hi \u00a0", 100, "hi"),
        ("zero\u200bwidth", 100, "zero\u200bwidth"),
        ("a\u180eb", 100, "a\u180eb"),
        # The cut counts runes and trims the space it lands on.
        ("abcdef", 6, "abcdef"),
        ("aaaa bbbb", 6, "aaaa…"),
        ("🎬" * 5, 4, "🎬🎬🎬…"),
        ("", 10, ""),
        ("**", 100, ""),
    ],
)
def test_clean_text_matches_go(text, limit, want):
    assert clean_text(text, limit) == want
