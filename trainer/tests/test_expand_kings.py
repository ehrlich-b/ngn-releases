"""Weight-only initialization from a coarser NGP2 king map."""

import unittest

import torch

from trainer.expand_kings import expand_kings
from trainer.king_buckets import load_map
from trainer.ngp2_model import NGP2NNUE
from trainer.train import initialize_weights


class ExpandKingsTests(unittest.TestCase):
    def setUp(self):
        self.old = load_map("kb16", 32)
        self.new = load_map("kb32", 32)
        model = NGP2NNUE("stack-dual-skip", 64, self.old, True, 8, pp3wide=True)
        with torch.no_grad():
            model.w1_shared.fill_(0.25)
            model.psqt.normal_()
            model.pp3wide_weights.normal_()
        self.source = dict(model=model.state_dict(), optimizer={"step": 1},
                           config=dict(king_map=list(self.old), kb_map="kb16"))

    def test_split_and_strict_load(self):
        result = expand_kings(self.source, "kb32")
        self.assertEqual(self.new, tuple(4 * r + min(f, 7 - f) for r in range(8) for f in range(8)))
        self.assertEqual(result["config"]["king_map"], list(self.new))
        self.assertEqual(result["config"]["kb_map"], "kb32")
        self.assertNotIn("optimizer", result)
        self.assertIn("optimizer", self.source)
        state = result["model"]
        self.assertEqual(state["king_map"].dtype, torch.int64)
        self.assertEqual(state["king_map"].tolist(), list(self.new))
        for key, before in self.source["model"].items():
            if key in ("w1", "psqt"):
                for parent, child in zip(self.old, self.new):
                    self.assertTrue(torch.equal(before.view(16, 768, -1)[parent],
                                                state[key].view(32, 768, -1)[child]))
            elif key != "king_map":
                self.assertTrue(torch.equal(before, state[key]), key)
        model = NGP2NNUE("stack-dual-skip", 64, self.new, True, 8, pp3wide=True)
        with self.assertRaisesRegex(ValueError, "king map differs"):
            initialize_weights(model, self.source)
        initialize_weights(model, result)
        state["w1"][8 * 768, 0] += 1
        self.assertFalse(torch.equal(state["w1"][8 * 768], state["w1"][9 * 768]))

    def test_reject_inconsistent_and_merged_maps(self):
        self.source["config"]["king_map"][0] = 1
        with self.assertRaisesRegex(ValueError, "maps differ"):
            expand_kings(self.source, "kb32")
        self.source["model"]["king_map"][0] = 1
        with self.assertRaisesRegex(ValueError, "merges"):
            expand_kings(self.source, "kb32")

    def test_reject_bad_row_count(self):
        self.source["model"]["psqt"] = self.source["model"]["psqt"][:-1]
        with self.assertRaisesRegex(ValueError, "rows for psqt"):
            expand_kings(self.source, "kb32")
