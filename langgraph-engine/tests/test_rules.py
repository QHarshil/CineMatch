import pytest

from cinematch_engine.rules import is_question_or_decline, normalized_words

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
