"""Scalar T50416 row, blocker and directed-compression checks."""

from collections import Counter, namedtuple
from hashlib import sha256
from itertools import permutations, product
from math import gcd
import unittest

from trainer.t50416 import T50416_ROWS, T50416_SHA256, t50416_bags, t50416_indices, t50416_keys


Position = namedtuple("Position", "squares pieces stm")
SIZES = ((0, 84, 0, 84, 0), (284, 168, 336, 336, 336), (448, 560, 280, 560, 0),
         (672, 896, 896, 448, 0), (1120, 1456, 1456, 1456, 728))
ANCHORS = {
    (0, 0, 0, 1, 8, 17): 0, (0, 0, 1, 1, 8, 17): 168, (0, 0, 1, 3, 8, 17): 252,
    (0, 1, 0, 0, 0, 10): 336, (0, 1, 0, 0, 0, 17): 337, (0, 1, 0, 1, 8, 2): 620,
    (1, 0, 0, 1, 55, 46): 25291, (1, 4, 1, 4, 63, 62): 50415,
}


def position(board, stm=0):
    return Position(tuple(board), tuple(board.values()), stm)


def directed_keys():
    """All nonking, non-P/P attacks before packing, with strictly interior squares."""
    for c, a, s, t in product(range(2), range(5), range(64), range(64)):
        dx, dy = t % 8 - s % 8, t // 8 - s // 8
        if s == t:
            continue
        between = ()
        if a == 0:
            if s // 8 in (0, 7) or abs(dx) != 1 or dy != (1 if c == 0 else -1):
                continue
        elif a == 1:
            if dx * dx + dy * dy != 5:
                continue
        else:
            if not ((a in (2, 4) and abs(dx) == abs(dy)) or (a in (3, 4) and (not dx or not dy))):
                continue
            step = (t - s) // gcd(dx, dy)
            between = tuple(range(s + step, t, step))
        for d, b in product(range(2), range(5)):
            if b != 0 or (a != 0 and t // 8 not in (0, 7)):
                yield bytes((c, a, d, b, s, t)), between


class T50416Tests(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.rows = {key: i for i, key in enumerate(t50416_keys())}
        cls.paths = dict(directed_keys())
        cls.directed = {}
        cls.packed = [0] * T50416_ROWS
        cls.multiplicity = Counter()
        for key in cls.paths:
            c, a, d, b, s, t = key
            kept = key if key in cls.rows else bytes((d, b, c, a, t, s))
            row = cls.rows[kept]
            value = int.from_bytes(sha256(key).digest()[:2], "big") % 63 - 31
            cls.directed[key] = value
            cls.packed[row] += value
            cls.multiplicity[row] += 1

    def test_all_slots(self):
        keys = t50416_keys()
        self.assertEqual(len(keys), 50416)
        self.assertEqual(len(self.rows), 50416)
        self.assertEqual(T50416_SHA256,
                         "b3761c409f9409bc745184cd1f57dd9b44f90a603bd3453267fa7a150b82253f")
        self.assertEqual(sha256(b"".join(keys)).hexdigest(), T50416_SHA256)
        classes = Counter(key[:4] for key in keys)
        self.assertEqual(len(classes), 80)
        row = invalid = 0
        for c, a, d, b in product(range(2), range(6), range(2), range(6)):
            count = SIZES[a][b] if a < 5 and b < 5 else 0
            self.assertEqual(classes[bytes((c, a, d, b))], count)
            for s, t in product(range(64), repeat=2):
                key = bytes((c, a, d, b, s, t))
                if count and key in self.paths and (a != b or s > t):
                    self.assertEqual(self.rows.get(key), row, key)
                    row += 1
                else:
                    self.assertNotIn(key, self.rows)
                    invalid += 1
        self.assertEqual((row + invalid, row, invalid), (589824, 50416, 539408))
        for key, expected in ANCHORS.items():
            self.assertEqual(self.rows[bytes(key)], expected)
        self.assertNotIn(bytes((0, 1, 0, 1, 2, 8)), self.rows)

    def test_five_boards(self):
        boards = [{63: 11, 17: 7, 8: 0, 3: 5}, {17: 11, 8: 0, 3: 5},
                  {63: 11, 17: 7, 8: 0, 4: 5}, {59: 11, 32: 9, 8: 3, 3: 5},
                  {59: 11, 17: 6, 8: 0, 3: 5}]
        for stm in (0, 1):
            self.assertEqual(t50416_bags(position(board, stm) for board in boards),
                             ([168, 181, 34785, 25291, 25291, 34915],
                              [0, 1, 1, 2, 3, 3, 4, 4, 5, 6, 6]))
        self.assertEqual(t50416_bags([position(boards[1])]), ([], [0, 0, 0]))
        self.assertEqual(t50416_indices(position({3: 5, 59: 11, 8: 0, 17: 1}), 0), [0])

    def check_contacts(self, board):
        bags = []
        pos = position(board)
        for side in (0, 1):
            king = pos.squares[pos.pieces.index(5 + 6 * side)]
            flip = 56 * side + (7 if king & 4 else 0)
            oriented = {s ^ flip: (p + 6 * side) % 12 for s, p in board.items()}
            expected, total = [], 0
            for s, t in permutations(sorted(board), 2):
                x, y = s ^ flip, t ^ flip
                key = bytes((*divmod(oriented[x], 6), *divmod(oriented[y], 6), x, y))
                if key not in self.paths or any(z in oriented for z in self.paths[key]):
                    continue
                total += self.directed[key]
                if key in self.rows:
                    expected.append(self.rows[key])
            rows = t50416_indices(pos, side)
            self.assertEqual(rows, expected, (pos, side))
            self.assertEqual(sum(self.packed[i] for i in rows), total, (pos, side))
            bags.append(sorted(rows))
        self.assertEqual(len(bags[0]), len(bags[1]), pos)
        return bags

    def test_directed_fingerprints_and_blockers(self):
        self.assertEqual(len(self.directed), 63408)
        self.assertEqual(Counter(self.multiplicity.values()), {1: 37424, 2: 12992})
        self.assertLessEqual(max(map(abs, self.packed)), 62)
        for (c, a, d, b, s, t), path in self.paths.items():
            free = (q for q in range(64) if q not in (s, t) and q not in path)
            board = {s: c * 6 + a, t: d * 6 + b, next(free): 5, next(free): 11}
            self.check_contacts(board)
            for blocker in path:
                self.check_contacts({**board, blocker: 7})

    def test_symmetries_and_excluded_blockers(self):
        # King and excluded queen on a rook ray, a pin, doubled pawns, both mirror
        # boundaries, and resulting boards after en passant, castling and promotion.
        boards = [
            {0: 3, 16: 11, 40: 7, 3: 5}, {0: 3, 16: 10, 40: 7, 3: 5, 60: 11},
            {3: 5, 11: 1, 59: 9, 28: 3, 63: 11, 8: 0, 16: 0},
            {4: 5, 8: 3, 15: 9, 59: 11}, {3: 5, 8: 3, 15: 9, 60: 11},
            {3: 5, 59: 11, 32: 3, 39: 7, 43: 0}, {6: 5, 5: 3, 61: 7, 58: 11},
            {3: 5, 59: 11, 56: 0, 58: 3, 63: 7},
        ]
        boards.extend({3: 5, 60: 11, 63: piece, 55: 9, 46: 7} for piece in (1, 2, 3, 4))
        for board in boards:
            bags = self.check_contacts(board)
            self.assertEqual(self.check_contacts({s ^ 7: p for s, p in board.items()}), bags)
            swapped = {s ^ 56: (p + 6) % 12 for s, p in board.items()}
            self.assertEqual(self.check_contacts(swapped), bags[::-1])

    def test_mirror_reverses_the_retained_rook(self):
        for side in (0, 1):
            rooks = {8: 3, 15: 9}
            kings = {59 - 56 * side: 11 - 6 * side}
            bags = []
            for file in (3, 4):
                board = {**rooks, **kings, 56 * side + file: 5 + 6 * side}
                bags.append(self.check_contacts(board))
            self.assertEqual(bags[0][1 - side], bags[1][1 - side])
            self.assertNotEqual(bags[0][side], bags[1][side])

    def test_invalid_inputs(self):
        for pos in (Position([0], [5], 0), Position([1, 1], [5, 11], 1),
                    Position([0, 64], [5, 11], 1), Position([0, 1], [5], 1),
                    Position([0, 1], [5, 11], 2), Position([0, 1], [5, 9], 1),
                    Position([0, 1, 2], [5, 11, 5], 0), Position([0, 1, 2], [5, 11, 12], 1),
                    Position([0, 1, -1], [5, 11, 0], 0), Position([0, 1], [5, 11.0], 0),
                    Position(range(33), [5, 11] + [0] * 31, 0)):
            with self.assertRaises(ValueError):
                t50416_indices(pos, 0)
        with self.assertRaises(ValueError):
            t50416_indices(Position([0, 1], [5, 11], 0), 2)


if __name__ == "__main__":
    unittest.main()
