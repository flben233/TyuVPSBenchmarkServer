from webssh.thinking_parser import ThoughtParser, split_thinking_content


class TestThoughtTagParsing:
    """Tests for <thought>...</thought> tag parsing."""

    def test_split_complete_text(self):
        content, thinking = split_thinking_content(
            "hello<thought>secret</thought>world"
        )

        assert content == "helloworld"
        assert thinking == "secret"

    def test_split_tags_across_chunks(self):
        parser = ThoughtParser()

        assert parser.feed("hello<thou") == ("hello", "")
        assert parser.feed("ght>secret</th") == ("", "secret")
        assert parser.feed("ought>world") == ("world", "")
        assert parser.flush() == ("", "")

    def test_tag_at_start(self):
        content, thinking = split_thinking_content("<thought>reasoning</thought>answer")

        assert content == "answer"
        assert thinking == "reasoning"

    def test_tag_at_end(self):
        content, thinking = split_thinking_content("answer<thought>trailing</thought>")

        assert content == "answer"
        assert thinking == "trailing"

    def test_tag_only(self):
        content, thinking = split_thinking_content("<thought>just thinking</thought>")

        assert content == ""
        assert thinking == "just thinking"

    def test_empty_thinking(self):
        content, thinking = split_thinking_content("before<thought></thought>after")

        assert content == "beforeafter"
        assert thinking == ""

    def test_multiline_thinking(self):
        text = "line1\n<thought>\nstep 1\nstep 2\n</thought>\nline2"
        content, thinking = split_thinking_content(text)

        assert "line1" in content
        assert "line2" in content
        assert "step 1" in thinking
        assert "step 2" in thinking

    def test_multiple_blocks(self):
        parser = ThoughtParser()

        c1, t1 = parser.feed("a<thought>first</thought>b<thought>second</thought>c")
        assert c1 == "abc"
        assert t1 == "firstsecond"
        assert parser.flush() == ("", "")


class TestThinkTagParsing:
    """Tests for <think>...</think> tag parsing (Qwen3 series)."""

    def test_split_complete_text(self):
        content, thinking = split_thinking_content("hello<think>secret</think>world")

        assert content == "helloworld"
        assert thinking == "secret"

    def test_split_tags_across_chunks(self):
        parser = ThoughtParser()

        assert parser.feed("hello<thi") == ("hello", "")
        assert parser.feed("nk>secret</thi") == ("", "secret")
        assert parser.feed("nk>world") == ("world", "")
        assert parser.flush() == ("", "")

    def test_tag_at_start(self):
        content, thinking = split_thinking_content("<think>reasoning</think>answer")

        assert content == "answer"
        assert thinking == "reasoning"

    def test_tag_at_end(self):
        content, thinking = split_thinking_content("answer<think>trailing</think>")

        assert content == "answer"
        assert thinking == "trailing"

    def test_tag_only(self):
        content, thinking = split_thinking_content("<think>just thinking</think>")

        assert content == ""
        assert thinking == "just thinking"

    def test_empty_thinking(self):
        content, thinking = split_thinking_content("before<think>></think>after")

        assert content == "beforeafter"
        assert thinking == ">"

    def test_no_tags_returns_content_as_is(self):
        parser = ThoughtParser()

        assert parser.feed("plain text no tags") == ("plain text no tags", "")
        assert parser.flush() == ("", "")

    def test_multiple_blocks_in_one_feed(self):
        parser = ThoughtParser()

        c, t = parser.feed("a<think>first</think>b<think>second</think>c")
        assert c == "abc"
        assert t == "firstsecond"
        assert parser.flush() == ("", "")

    def test_multiple_blocks_across_feeds(self):
        parser = ThoughtParser()

        c1, t1 = parser.feed("a<think>first")
        assert c1 == "a"
        assert t1 == "first"

        c2, t2 = parser.feed("second</think>b")
        assert c2 == "b"
        assert t2 == "second"

        assert parser.flush() == ("", "")

    def test_flush_drains_buffer_in_content_mode(self):
        parser = ThoughtParser()

        assert parser.feed("hello<") == ("hello", "")
        assert parser.flush() == ("<", "")

    def test_flush_drains_buffer_in_thought_mode(self):
        parser = ThoughtParser()

        assert parser.feed("x<think>partial") == ("x", "partial")
        assert parser.flush() == ("", "")

    def test_split_open_tag_two_chunks(self):
        parser = ThoughtParser()

        assert parser.feed("text<th") == ("text", "")
        assert parser.feed("ink>body</think>end") == ("end", "body")
        assert parser.flush() == ("", "")

    def test_split_close_tag_two_chunks(self):
        parser = ThoughtParser()

        assert parser.feed("x<think>body</th") == ("x", "body")
        assert parser.feed("ink>rest") == ("rest", "")
        assert parser.flush() == ("", "")

    def test_mixed_tags_different_feeds(self):
        parser = ThoughtParser()

        c1, t1 = parser.feed("a<thought>b</thought>c")
        assert c1 == "ac"
        assert t1 == "b"

        c2, t2 = parser.feed("d<think>e</think>f")
        assert c2 == "df"
        assert t2 == "e"

        assert parser.flush() == ("", "")

    def test_consecutive_think_tags(self):
        parser = ThoughtParser()

        c1, t1 = parser.feed("a<think>first</think>")
        assert c1 == "a"
        assert t1 == "first"

        c2, t2 = parser.feed("<think>second</think>b")
        assert c2 == "b"
        assert t2 == "second"

        assert parser.flush() == ("", "")

    def test_multiline_thinking(self):
        text = "line1\n<think>\nstep 1\nstep 2\nstep 3\n</think>\nline2"
        content, thinking = split_thinking_content(text)

        assert "line1" in content
        assert "line2" in content
        assert "step 1" in thinking
        assert "step 3" in thinking

    def test_think_content_is_not_buffered_prematurely(self):
        parser = ThoughtParser()

        c, t = parser.feed("x<think>hello world</think>y")
        assert c == "xy"
        assert t == "hello world"


class TestMixedTagFormats:
    """Tests for mixing <thought> and <think> tags."""

    def test_thought_then_think(self):
        parser = ThoughtParser()

        c1, t1 = parser.feed("a<thought>b</thought>c")
        assert c1 == "ac"
        assert t1 == "b"

        c2, t2 = parser.feed("d<think>e</think>f")
        assert c2 == "df"
        assert t2 == "e"

        assert parser.flush() == ("", "")

    def test_think_then_thought(self):
        parser = ThoughtParser()

        c1, t1 = parser.feed("a<think>b</think>c")
        assert c1 == "ac"
        assert t1 == "b"

        c2, t2 = parser.feed("d<thought>e</thought>f")
        assert c2 == "df"
        assert t2 == "e"

        assert parser.flush() == ("", "")


class TestEdgeCases:
    """Edge case tests for ThoughtParser."""

    def test_empty_input(self):
        parser = ThoughtParser()
        assert parser.feed("") == ("", "")
        assert parser.flush() == ("", "")

    def test_only_lt_in_content(self):
        parser = ThoughtParser()
        result = parser.feed("a < b")
        c, t = result
        assert c == "a "
        assert t == ""
        flushed_c, flushed_t = parser.flush()
        assert c + flushed_c == "a < b"

    def test_flush_empty(self):
        parser = ThoughtParser()
        assert parser.flush() == ("", "")

    def test_split_thinking_content_no_tags(self):
        content, thinking = split_thinking_content("just plain text")

        assert content == "just plain text"
        assert thinking == ""

    def test_split_thinking_content_empty(self):
        content, thinking = split_thinking_content("")

        assert content == ""
        assert thinking == ""
