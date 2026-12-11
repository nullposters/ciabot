"""Topics (experimental): keywords and topic scores, with a fake embedding model."""

from ciabot.topics import Topics, candidates, plain_text

from .conftest import fake_embed


def words(text, spans):
    return [text[start:end] for start, end in spans]


def test_plain_text_drops_what_is_never_matched():
    assert plain_text("look <@123>  at\n`code` this https://x.test/a") == "look at this"


def test_candidates_skip_stopwords_short_words_and_masked_text():
    text = "The CAT, (cat) the cat’s dog! ok lol a <@1> https://x.test/cat `cat` ox"
    found = candidates(text)
    assert list(found) == ["cat", "cat's", "dog"]
    assert words(text, found["cat"]) == ["CAT", "cat"]  # every place, punctuation left out
    assert words(text, found["dog"]) == ["dog"]


def test_keywords_rank_the_word_closest_to_the_message():
    topics = Topics(fake_embed)
    text = "my cat knocked the coffee over"
    ranked = topics.keywords(text)
    assert words(text, ranked[0]) == ["cat"]
    assert {text[s:e] for (s, e), *_ in ranked[1:]} == {"knocked", "coffee"}


def test_keywords_of_a_message_without_candidates():
    assert Topics(fake_embed).keywords("lol ok same") == []


def test_scores_take_the_best_example():
    topics = Topics(fake_embed)
    scores = topics.scores("taking my hamster to the vet", [["food", "pizza"], ["pets", "dog"], ["boss"]])
    assert scores[1] > 0.9 and scores[0] < 0.1 and scores[2] < 0.1


def test_short_messages_are_not_scored():
    assert Topics(fake_embed).scores("cat", [["pets"]]) is None
    assert Topics(fake_embed).scores("<@1> cat https://x.test", [["pets"]]) is None


def test_vectors_are_cached():
    calls = []

    def embed(texts):
        calls.append(list(texts))
        return fake_embed(texts)

    topics = Topics(embed)
    topics.scores("my cat is great", [["pets", "dog"]])
    topics.scores("my dog is great", [["pets", "dog"]])
    assert calls == [["my cat is great", "pets", "dog"], ["my dog is great"]]


def test_without_the_optional_packages_topics_are_off(monkeypatch, tmp_path, caplog):
    import logging
    import sys

    from ciabot.topics import load

    monkeypatch.setitem(sys.modules, "fastembed", None)  # import fastembed now fails
    with caplog.at_level(logging.INFO):
        assert load("any-model", tmp_path) is None
    assert "install requirements-topics.txt" in caplog.text
