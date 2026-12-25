"""Small fixed archive fixtures for row sampling and exact board statistics."""

from pathlib import Path
from struct import pack
from tempfile import TemporaryDirectory
import unittest

from trainer.audit_archive import audit, shared_boards


def archive_row(squares, codes, score, result, padding=0):
    occupancy = sum(1 << square for square in squares)
    # All fixture boards have our king on e1 and their king on e8.
    pieces = sum(code << (4 * i) for i, code in enumerate(codes))
    pieces |= padding << (4 * len(codes))
    return pack("<Q16shBBB3x", occupancy, pieces.to_bytes(16, "little"), score, result, 4, 4)


class AuditArchiveTests(unittest.TestCase):
    def test_exact_boards_material_and_label_boundaries(self):
        kings = ((4, 60), (5, 13))
        queens = ((4, 11, 51, 60), (5, 4, 12, 13))
        pawns = ((4, 11, 51, 60), (5, 0, 8, 13))
        first_rows = [
            archive_row(*kings, -32768, 2),
            archive_row(*kings, 2000, 0, padding=15),
            archive_row(*queens, 2001, 0),
            archive_row(*queens, -2000, 1),
            archive_row(*pawns, 0, 2),
        ]
        second_rows = [archive_row(*kings, 400, 1), archive_row(*pawns, -1, 0)]
        with TemporaryDirectory() as directory:
            first, second = Path(directory) / "first.bf", Path(directory) / "second.bf"
            first.write_bytes(b"".join(first_rows))
            second.write_bytes(b"".join(second_rows))
            summary, boards = audit(first, 5, 71, 0, 2, 400)
            other_summary, other_boards = audit(second, 2, 71, 1, 1, 400)
            first_sample, _ = audit(first, 3, 71, 0, 1, 400)
            second_sample, _ = audit(first, 3, 71, 0, 4, 400)
        self.assertEqual(first_sample, second_sample)
        score = summary["score"]
        self.assertEqual(score["loss_draw_win"], [2, 1, 2])
        self.assertEqual(score["quantiles"]["0"], -32768)
        self.assertEqual(score["absolute_quantiles"]["100"], 32768)
        self.assertEqual(score["abs_score_above_2000"], 2)
        self.assertEqual(score["opposite_sign_decisive"], 3)
        self.assertEqual(score["opposite_sign_decisive_abs_above_2000"], 2)
        self.assertEqual(score["zero_score_decisive"], 1)
        self.assertEqual(score["draw_abs_at_least_k"], 1)
        self.assertEqual(other_summary["score"]["draw_abs_at_least_k"], 1)
        board = summary["board"]
        self.assertEqual(board["total_pieces_with_kings"]["histogram"], {"2": 2, "4": 3})
        self.assertEqual(board["phase"]["histogram"], {"0": 3, "10": 2})
        self.assertEqual(board["total_material_pawn_units"]["histogram"], {"0": 2, "2": 1, "18": 2})
        self.assertEqual(board["stm_minus_opponent_material_pawn_units"]["histogram"], {"0": 5})
        self.assertEqual(board["piece_totals_pnbrq_by_stm_then_opponent"], [[1, 0, 0, 0, 2]] * 2)
        self.assertEqual(board["duplicates"], {
            "distinct_boards": 3, "extra_rows": 2, "repeated_boards": 2,
            "rows_on_repeated_boards": 4, "max_multiplicity": 2,
        })
        self.assertEqual(shared_boards(boards, other_boards), {
            "shared_distinct_boards": 2, "rows_by_source": [3, 2],
        })


if __name__ == "__main__":
    unittest.main()
