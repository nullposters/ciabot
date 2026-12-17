"""Topics (spec 11): keywords and topic scores, with a fake embedding model."""

import logging
import sys
import types

import pytest

from ciabot import topics as topics_module
from ciabot.topics import Topics, candidates, load, plain_text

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


def test_keywords_rank_every_candidate_ties_by_first_appearance():
    text = "pizza night with dogs and more cats"
    # dogs and cats tie (both pets); pizza is the message's other topic; night is about nothing.
    assert [words(text, spans) for spans in Topics(fake_embed).keywords(text)] == [
        ["dogs"],
        ["cats"],
        ["pizza"],
        ["night"],
    ]


def test_a_word_of_only_punctuation_is_no_candidate():
    assert list(candidates("cat ... dog")) == ["cat", "dog"]


def test_keywords_of_a_message_without_candidates():
    assert Topics(fake_embed).keywords("lol ok same") == []


def test_scores_take_the_best_example():
    topics = Topics(fake_embed)
    scores = topics.scores("taking my hamster to the vet", [["food", "pizza"], ["pets", "dog"], ["boss"]])
    assert scores[1] > 0.9 and scores[0] < 0.1 and scores[2] < 0.1


def test_an_empty_topic_scores_the_lowest():
    assert Topics(fake_embed).scores("my cat is great", [[], ["pets"]])[0] == -1.0


def test_a_text_the_model_maps_to_zero_is_close_to_nothing():
    def embed(texts):
        return [[0.0, 0.0] if t == "nothing" else [3.0, 4.0] for t in texts]

    assert Topics(embed).vectors(["nothing", "else"]) == [[0.0, 0.0], [0.6, 0.8]]
    assert Topics(embed).scores("my cat", [["nothing"], ["else"]]) == [0.0, pytest.approx(1.0)]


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


def test_the_cache_drops_the_oldest_texts(monkeypatch):
    monkeypatch.setattr(topics_module, "MAX_CACHED", 2)
    calls = []

    def embed(texts):
        calls.append(list(texts))
        return fake_embed(texts)

    topics = Topics(embed)
    for text in ["cat", "dog", "pizza"]:
        topics.vectors([text])
    topics.vectors(["dog", "pizza"])  # still cached
    topics.vectors(["cat"])  # dropped
    assert calls == [["cat"], ["dog"], ["pizza"], ["cat"]]


def test_texts_that_do_not_fit_the_cache_are_still_embedded(monkeypatch):
    texts = ["cat", "pizza", "zelda"]
    expected = Topics(fake_embed).vectors(texts)
    monkeypatch.setattr(topics_module, "MAX_CACHED", 2)
    assert Topics(fake_embed).vectors(texts) == expected


def test_a_model_that_answers_with_the_wrong_number_of_vectors_is_an_error():
    with pytest.raises(ValueError):
        Topics(lambda texts: fake_embed(texts)[:-1]).vectors(["cat", "dog"])


def test_vectors_of_different_sizes_are_an_error():
    def embed(texts):
        return [[1.0] * len(t) for t in texts]

    with pytest.raises(ValueError):
        Topics(embed).keywords("hello cats")


class FakeEngine:
    """Stands in for fastembed.TextEmbedding."""

    made = []

    def __init__(self, model, *, cache_dir, threads):
        if model == "broken":
            raise OSError("download failed")
        self.made.append((model, cache_dir, threads))

    def embed(self, texts):
        return (tuple(int(x) for x in v) for v in fake_embed(texts))


@pytest.fixture
def fastembed(monkeypatch):
    module = types.ModuleType("fastembed")
    module.TextEmbedding = FakeEngine
    monkeypatch.setitem(sys.modules, "fastembed", module)
    FakeEngine.made = []
    return module


def test_load_uses_the_model_in_the_cache_folder(fastembed, tmp_path, caplog):
    with caplog.at_level(logging.INFO):
        topics = load("some/model", tmp_path)
    assert FakeEngine.made == [("some/model", str(tmp_path), 2)]
    assert caplog.messages == ["Topic model some/model loaded"]
    assert topics.vectors(["cat", "cat"]) == [[1.0, 0.0, 0.0, 0.0]] * 2
    assert load("other", tmp_path, threads=8) is not None
    assert FakeEngine.made[-1] == ("other", str(tmp_path), 8)


def test_a_model_that_fails_to_load_turns_topics_off(fastembed, tmp_path, caplog):
    with caplog.at_level(logging.INFO):
        assert load("broken", tmp_path) is None
    assert caplog.messages == ["Topics are off: could not load the model broken"]
    assert "download failed" in caplog.text


def test_without_the_optional_packages_topics_are_off(monkeypatch, tmp_path, caplog):
    monkeypatch.setitem(sys.modules, "fastembed", None)  # import fastembed now fails
    with caplog.at_level(logging.INFO):
        assert load("any-model", tmp_path) is None
    assert caplog.messages == [
        "Topics are off: install requirements-topics.txt to use keyword redaction and topic tallies"
    ]
