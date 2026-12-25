import hashlib
import json
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest
from unittest.mock import patch

import numpy as np
import torch

from trainer.archive import ARCHIVE_DTYPE, Archive
from trainer.ngp2_model import NGP2NNUE
from trainer.ngnp_split import ContentShards
from trainer.sparse_features import SparseFeatures
from trainer.export import export_bytes, export_state
from trainer.t50416_checkpoint import load_checkpoint, publish, resolve
from trainer.tests.synthetic import random_records
from trainer.tests.test_archive import archive_fixture
from trainer.tests.test_t50416_decode import MAP, decode_t
from trainer.train import initialize_weights, mixed_validation_metrics, parse_training_args, with_ft_decay


def model_t(h=64, **kw):
    opts = dict(head_kind="stack-dual-skip", hidden=h, king_map=MAP, king_factorizer=True,
                psqt_buckets=8, pp3wide=True, sparse_features=True, t50416=True)
    return NGP2NNUE(**{**opts, **kw})


class TTraining(unittest.TestCase):
    def test_zero(self):
        torch.manual_seed(204)
        old = model_t(t50416=False)
        rng = torch.get_rng_state()
        torch.manual_seed(204)
        new = model_t()
        self.assertTrue(torch.equal(rng, torch.get_rng_state()))
        for key, tensor in old.state_dict().items():
            self.assertTrue(torch.equal(tensor, new.state_dict()[key]), key)
        raw = torch.from_numpy(random_records(19, np.random.default_rng(19)).view(np.uint8).reshape(-1,32))
        features, stm, _, _, bucket = decode_t(raw)
        for method in ("forward_float", "forward_quantized"):
            a = getattr(old, method)(features[:2], stm, bucket)
            b = getattr(new, method)(features, stm, bucket)
            self.assertTrue(torch.equal(a, b))
        for source, target in ((old,new), (new,old)):
            with self.assertRaises(ValueError):
                initialize_weights(target, {"model":source.state_dict()})
        for opts in (dict(sparse_features=False),dict(pp3wide=False),dict(king_map=[0]*64),
                     dict(sigma_head=True),dict(hidden=48),dict(psqt_buckets=0),dict(head_kind="affine-i16")):
            with self.assertRaises(ValueError):
                model_t(**opts)
        cli = ["--data","unused","--out","unused","--t50416","--head-kind","stack-dual-skip",
               "--psqt-buckets","8","--pp3wide","--sparse-features"]
        self.assertTrue(parse_training_args(cli)[1].t50416)
        for bad in (cli[:-1], cli + ["--sigma-head"], cli + ["--format","5"], cli + ["--buckets","4"]):
            with self.assertRaises(SystemExit):
                parse_training_args(bad)

    def test_incidence(self):
        torch.manual_seed(12)
        m = model_t()
        groups = with_ft_decay(m, m.optimizer_groups(.017), .003)
        opt = torch.optim.AdamW(groups, lr=.001)
        w = m.t50416_weights
        for p, expected in ((w,.003),(m.pp3wide_weights,.003),(m.head_weights[0],.017)):
            self.assertEqual([g["weight_decay"] for g in opt.param_groups for v in g["params"] if v is p],
                             [expected])
        raw = torch.from_numpy(random_records(2, np.random.default_rng(17)).view(np.uint8).reshape(-1,32))
        (ps, pp, _), stm, _, _, b = decode_t(raw)
        t = SparseFeatures(torch.tensor([0,0,2,2,1,0]),torch.tensor([0,3,3,5,6]))
        incidence = torch.tensor([[2,0,1],[0,0,0],[0,1,1],[1,0,0]],dtype=torch.float32)
        with torch.no_grad():
            m.w1.zero_()
            m.b1.fill_(.25)
            m.head_weights[0][:,15].fill_(.01)
        held = []
        activate = m._activation
        def spy(acc, *args):
            acc.retain_grad()
            held.append(acc)
            return activate(acc, *args)
        with patch.object(m, "_activation", spy):
            m((ps,pp,t),stm,b,collect_telemetry=True).sum().backward()
        expected = incidence.T @ held[0].grad
        torch.testing.assert_close(w.grad[:3], expected, atol=1e-6, rtol=1e-6)
        self.assertTrue(all(x.count_nonzero() for x in expected.chunk(2, dim=1)))
        self.assertEqual(int(w.grad[3:].count_nonzero()),0)
        self.assertEqual(m.t_visits[:3].tolist(),[3,1,2])
        self.assertGreater(m.gradient_telemetry()["t_grad_norm"],0)
        opt.step()
        self.assertTrue(w.count_nonzero())
        self.assertFalse(w[3:].count_nonzero())

    def test_clip(self):
        m = model_t()
        w = m.t50416_weights
        opt = torch.optim.AdamW([w], lr=1)
        w.grad = torch.zeros_like(w)
        w.grad[168,:2] = torch.tensor([1.,-1.])
        psqt = m.effective_psqt().detach().clone()
        opt.step()
        self.assertGreater(w[168,1], .5)
        m.clip_quantized()
        self.assertTrue(torch.equal(w[168,:2],torch.tensor([-126/254,126/254])))
        self.assertTrue(torch.equal(psqt,m.effective_psqt()))
        self.assertTrue(torch.isfinite(opt.state[w]["exp_avg_sq"]).all())
        self.assertFalse(m.t_bad)
        with torch.no_grad():
            w[0,0] = float("inf")
        m.clip_quantized()
        self.assertTrue(m.t_bad)


DRIVER = """
import os
from pathlib import Path
import trainer.train as tr
old, write = tr.device_batches, tr.export_state
def capture(*a, **kw):
    for batch in old(*a, **kw):
        with open('batches.raw', 'ab') as stream:
            stream.write(batch.numpy().tobytes())
        yield batch
def fail(state,path,*args):
    if Path('epoch-0001.json').exists():
        raise RuntimeError('injected during export')
    write(state,path,*args)
tr.device_batches = capture
if os.environ['T_INJECT']=='1':
    tr.export_state = fail
tr.main()
"""


BEST_DRIVER = """
import sys
import trainer.train as tr

validate, export = tr.validation_metrics, tr.export_state
resume = '--resume' in sys.argv
losses = iter([0.1, 0.3] if resume else [0.2, 0.1, 0.3])
epoch = 0
def measured(*args, **kwargs):
    global epoch
    epoch += 1
    metrics = validate(*args, **kwargs)
    metrics['validation_loss'] = next(losses)
    return metrics
def interrupted(state, path, *args):
    if path.name == 'best.nnue' and epoch == int(sys.argv[sys.argv.index('--epochs') + 1]):
        raise RuntimeError('injected legacy best export failure')
    export(state, path, *args)
    if not resume and path.parent.name.startswith('t50416-best-') and (path.parent.parent / 'best.json').exists():
        raise RuntimeError('injected best export failure')
tr.validation_metrics = measured
tr.export_state = interrupted
tr.main()
"""


PANEL_DRIVER = """
import sys
import trainer.train as tr
from trainer.ngp2_refeval import NGP2Network

target = bytes.fromhex(sys.argv.pop(1))
evaluate = NGP2Network.evaluate_record
def mismatch(net, record):
    return evaluate(net, record) + int(record.tobytes() == target)
NGP2Network.evaluate_record = mismatch
tr.main()
"""


class CheckpointTests(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.root = Path(temp.name)
        self.archive, self.ngnp = self.root / "archive.bf", self.root / "data.ngnp"
        rng = np.random.default_rng(927)
        rows = random_records(160, rng)
        np.array([archive_fixture(row) for row in rows], dtype=ARCHIVE_DTYPE).tofile(self.archive)
        random_records(160, rng).tofile(self.ngnp)
        self.common = ["--device", "cpu", "--threads", "1", "--precision", "fp32", "--batch", "8",
                       "--positions-per-epoch", "8", "--hidden", "64", "--head-kind", "stack-dual-skip",
                       "--king-factorizer", "--sparse-features", "--pp3wide", "--psqt-buckets", "8"]
        self.legacy = [*self.common, "--data-format", "archive", "--data", self.archive,
                       "--archive-holdout-modulus", "8", "--archive-split-seed", "13"]
        self.threats = [*self.legacy, "--t50416"]

    def invoke(self, *args, failure=None):
        proc = subprocess.run([sys.executable, "-B", *args], capture_output=True, text=True, timeout=300)
        if failure is None:
            self.assertEqual(proc.returncode, 0, proc.stderr)
        else:
            self.assertNotEqual(proc.returncode, 0)
            self.assertIn(failure, proc.stderr)

    def test_legacy_json_checkpoint(self):
        options = ["-m", "trainer.train", *self.common, "--data", self.ngnp, "--decay", "none", "--lr", "0"]
        self.invoke(*options, "--out", self.root, "--epochs", "1")
        binary = self.root / "checkpoint.json"
        (self.root / "epoch-0001.pt").rename(binary)
        expected = (self.root / "epoch-0001.nnue").read_bytes()
        self.invoke("-m", "trainer.export", binary, self.root / "export.nnue")
        self.assertEqual((self.root / "export.nnue").read_bytes(), expected)
        self.invoke(*options, "--out", self.root / "init", "--epochs", "1", "--seed", "17", "--init-from", binary)
        self.assertEqual((self.root / "init/epoch-0001.nnue").read_bytes(), expected)
        self.invoke(*options, "--out", self.root, "--epochs", "2", "--resume", binary)
        self.assertEqual((self.root / "epoch-0002.nnue").read_bytes(), expected)
        self.assertEqual(json.loads((self.root / "history.json").read_text())[-1]["step"], 2)

    def test_mixed_validation(self):
        self.invoke("-m", "trainer.train", *self.threats, "--out", self.root, "--epochs", "1",
                    "--ngnp-data", self.ngnp, "--ngnp-fraction", "1/4")
        manifest = self.root / "epoch-0001.json"
        alias = self.root / "manifest"
        alias.write_bytes(b" \n" + manifest.read_bytes())
        state = load_checkpoint(alias, "cpu")
        self.assertEqual(state["history"], json.loads((self.root / "history.json").read_text()))
        row, = state["history"]
        sources = row["validation_by_source"]
        archive = Archive([str(self.archive)], seed=13, holdout_modulus=8).holdout()
        ngnp = ContentShards([str(self.ngnp)], require_kings=True, seed=13, modulus=8,
                             archive_normalized=True, mirror_files=True).holdout()
        identity = []
        for name, data in (("archive", archive), ("ngnp", ngnp)):
            self.assertGreater(data.count, 0)
            metrics = sources[name]
            self.assertEqual(metrics["validation_n"], data.count)
            self.assertEqual(sum(b["n"] for b in metrics["t_material_bands"]), data.count)
            batches = list(data.batches(8, 0, shuffle=False))
            digest = hashlib.sha256()
            for batch in batches:
                digest.update(len(batch).to_bytes(4, "little") + batch.tobytes())
            self.assertEqual(metrics["validation_sha256"], digest.hexdigest())
            panel = hashlib.sha256(batches[0].tobytes()).hexdigest()
            self.assertEqual(metrics["raw_integer_residuals"]["sha256"], panel)
            identity.append([name, data.count, digest.hexdigest()])
        framed = json.dumps(identity, separators=(",", ":")).encode()
        self.assertEqual(row["validation_sha256"], hashlib.sha256(framed).hexdigest())
        total = sum(s["validation_records"] for s in sources.values())
        self.assertEqual(row["validation_n"], total)
        for key in ("validation_loss", "validation_loss_lambda_075", "validation_loss_result"):
            self.assertEqual(row[key], sum(s[key] * s["validation_records"] for s in sources.values()) / total)
        extra = [dict(sources[name], tag=name) for name in ("archive", "ngnp")]
        with patch("trainer.train.validation_metrics", side_effect=extra):
            mixed = mixed_validation_metrics(None, archive, ngnp, 8, "cpu", .9, 400)
        self.assertEqual(mixed["validation_sha256"], row["validation_sha256"])
        for name in ("archive", "ngnp"):
            self.assertEqual(mixed["validation_by_source"][name]["tag"], name)

    def test_mixed_export_panels(self):
        archive = Archive([str(self.archive)], seed=13, holdout_modulus=8).holdout()
        ngnp = ContentShards([str(self.ngnp)], require_kings=True, seed=13, modulus=8,
                             archive_normalized=True, mirror_files=True).holdout()
        panels = {name: next(iter(data.batches(8, 0, shuffle=False))) for name, data in
                  (("archive", archive), ("ngnp", ngnp))}
        self.assertTrue({r.tobytes() for r in panels["archive"]}.isdisjoint(r.tobytes() for r in panels["ngnp"]))
        for source, rows in panels.items():
            with self.subTest(source=source):
                folder = self.root / source
                self.invoke("-c", PANEL_DRIVER, rows[0].tobytes().hex(), *self.threats, "--out", folder,
                            "--epochs", "1", "--ngnp-data", self.ngnp, "--ngnp-fraction", "1/4",
                            failure=f"T50416 {source} holdout 0: exported")
                self.assertFalse((folder / "epoch-0001.json").exists())
                self.assertFalse(list(folder.glob("t50416-*")))

    def test_legacy_best_export_failure(self):
        for epochs in (1, 2):
            with self.subTest(epochs=epochs):
                folder = self.root / str(epochs)
                self.invoke("-c", BEST_DRIVER, *self.legacy, "--out", folder, "--epochs", str(epochs),
                            "--keep-best-only", failure="injected legacy best export failure")
                latest = load_checkpoint(folder / "latest.pt", "cpu")
                self.assertEqual(latest["epoch"], epochs)
                self.assertEqual(latest["history"][-1]["validation_loss"], (0.2, 0.1)[epochs - 1])
                self.assertEqual((folder / "latest.nnue").read_bytes(), export_bytes(latest["model"]))
                self.assertFalse((folder / "latest.json").exists())

    def test_best_export_failure(self):
        for epochs in (3, 2):
            with self.subTest(epochs=epochs):
                folder = self.root / str(epochs)
                latest, best = folder / "latest.json", folder / "best.json"
                args = ["-c", BEST_DRIVER, *self.threats, "--out", folder, "--epochs", str(epochs), "--keep-best-only"]
                self.invoke(*args, failure="injected best export failure")
                for manifest in (latest, best):
                    self.assertEqual(load_checkpoint(manifest, "cpu")["epoch"], 1)
                self.invoke(*args, "--resume", latest)
                saved = load_checkpoint(best, "cpu")
                final = load_checkpoint(latest, "cpu")
                self.assertEqual(saved["epoch"], 2)
                self.assertEqual(final["epoch"], epochs)
                self.assertEqual(saved["history"], final["history"][:2])
                self.assertEqual(saved["history"][-1]["validation_loss"], 0.1)
                self.assertEqual(json.loads((folder / "history.json").read_text()), final["history"])

    def test_generation_reader_race(self):
        self.invoke("-m", "trainer.train", *self.threats, "--out", self.root, "--epochs", "2")
        first, second = [load_checkpoint(self.root / f"epoch-{epoch:04d}.json", "cpu") for epoch in (1, 2)]
        for window in ("before_open", "before_load"):
            with self.subTest(window=window):
                folder = self.root / window
                folder.mkdir()
                manifest = folder / "latest.json"
                publish(folder, "latest", first, export_state)
                old = resolve(manifest)
                original_open, original_load, original_unlink = Path.open, torch.load, Path.unlink
                deleted = []
                replaced = False

                def replace():
                    nonlocal replaced
                    replaced = True
                    publish(folder, "latest", second, export_state)

                def open_file(path, *args, **kwargs):
                    if not replaced and window == "before_open" and path == old:
                        replace()
                    return original_open(path, *args, **kwargs)

                def load_file(*args, **kwargs):
                    if not replaced and window == "before_load":
                        replace()
                    return original_load(*args, **kwargs)

                def unlink(path, *args, **kwargs):
                    if path.parent == old.parent:
                        self.assertEqual(json.loads(manifest.read_text())["epoch"], 2)
                        deleted.append(path.name)
                    return original_unlink(path, *args, **kwargs)

                with patch.object(Path, "open", open_file), patch.object(torch, "load", load_file), \
                        patch.object(Path, "unlink", unlink):
                    read = load_checkpoint(manifest, "cpu")
                self.assertCountEqual(deleted, ["state.pt", "net.nnue", "net.nnue.json"])
                self.assertFalse(old.parent.exists())
                self.assertEqual(read["epoch"], 2 if window == "before_open" else 1)
                self.assertEqual(load_checkpoint(manifest, "cpu")["epoch"], 2)
                resolve(manifest).unlink()
                with self.assertRaises(FileNotFoundError):
                    load_checkpoint(manifest, "cpu")


class Restart(unittest.TestCase):
    def test_restart(self):
        import os
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            a, b, converter, manifest = [root / name for name in ("a.bf","b.binpack","convert","validated")]
            rows = np.array([archive_fixture(r) for r in random_records(96,np.random.default_rng(7))],
                            dtype=ARCHIVE_DTYPE)
            rows[:48].tofile(a)
            rows[48:].tofile(b)
            converter.write_text(f"#!{sys.executable}\nimport pathlib,sys\n"
                                 "sys.stdout.buffer.write(pathlib.Path(sys.argv[-1]).read_bytes())\n")
            converter.chmod(0o700)
            manifest.write_text(json.dumps(dict(valid=True, decoded=48, value_none_skipped=0,
                max_abs_raw=12000, sha256=hashlib.sha256(b.read_bytes()).hexdigest()))+"\n")
            options = ["--data-format","archive","--data",str(a),"--binpack-command",str(converter),
                       "--binpack-new",str(b),"--binpack-prefix",f"{b}=48","--binpack-workers","1",
                       "--binpack-manifest",str(manifest),"--archive-holdout-modulus","4",
                       "--archive-split-seed","20261006","--seed","20266208","--device","cpu",
                       "--threads","1","--precision","fp32","--head-kind","stack-dual-skip",
                       "--hidden","64","--king-factorizer","--sparse-features","--pp3wide","--t50416",
                       "--psqt-buckets","8","--weight-decay",".01","--ft-weight-decay",".003",
                       "--epochs","2","--positions-per-epoch","13","--batch","8","--decay","cosine",
                       "--telemetry-every","1","--trace-steps","2","--audit-batches","--out","."]
            def run(folder, *extra, fail="", inject=False):
                folder.mkdir(exist_ok=True)
                env = dict(os.environ,PYTHONPATH=str(Path(__file__).resolve().parents[2]),T_INJECT=str(int(inject)))
                proc = subprocess.run([sys.executable,"-c",DRIVER,*options,*extra],env=env,cwd=folder,
                                      capture_output=True,text=True,timeout=300)
                self.assertEqual(proc.returncode == 0, not fail, proc.stderr)
                if fail:
                    self.assertIn(fail,proc.stderr)
            def load(path):
                return torch.load(resolve(path),weights_only=True,map_location="cpu")
            direct, replay = root/"direct", root/"replay"
            run(direct)
            run(replay, fail="injected during export",inject=True)
            self.assertFalse((replay/"epoch-0002.json").exists())
            first = replay/"epoch-0001.json"
            old = load(first)
            self.assertEqual(old["step"],2)
            self.assertEqual(len(list(replay.glob("t50416-*"))),1)
            (replay/"history.json").write_text("[]")
            run(replay,"--resume",str(first))
            uninterrupted = (direct/"batches.raw").read_bytes()
            self.assertEqual(len(uninterrupted),26*32)
            timing = [json.loads(line) for line in (direct/"timing.jsonl").read_text().splitlines()]
            self.assertEqual([len(epoch["canonical_sha256"]) for epoch in timing],[2,2])
            stages = {stage[1] for stage in timing[0]["stages_step_name_host_ms_device_ms"]}
            self.assertTrue({"prefetch_wait","pin","H2D","PS_PP","T_lookup","T_compact","FT","head",
                             "backward","step","clip"} <= stages)
            self.assertEqual((replay/"batches.raw").read_bytes(),uninterrupted+uninterrupted[13*32:])
            left, right = [load(p/"epoch-0002.json") for p in (direct,replay)]
            self.assertEqual(json.loads((replay/"history.json").read_text()),right["history"])
            for key in ("model","optimizer","torch_rng","cuda_rng","epoch","step"):
                torch.testing.assert_close(left[key],right[key],rtol=0,atol=0)
            for one,two in zip(left["history"],right["history"]):
                for field in ("seconds","positions_per_second","steady_positions_per_second"):
                    one.pop(field)
                    two.pop(field)
                self.assertEqual(one,two)
            self.assertEqual(sum(right["history"][-1]["source_presentations_cumulative"].values()),26)
            self.assertTrue(right["model"]["t50416_weights"].count_nonzero())
            latest = root/"latest.json"
            publish(root, "latest", old, export_state)
            prior_generation = resolve(latest)
            original = latest.read_bytes()
            def interrupted(model, path):
                export_state(model, path)
                raise RuntimeError("interrupted after net")
            with self.assertRaisesRegex(RuntimeError, "interrupted after net"):
                publish(root, "latest", load(direct/"epoch-0002.json"), interrupted)
            self.assertEqual(latest.read_bytes(), original)
            self.assertEqual(resolve(latest), prior_generation)
            latest.write_text(json.dumps({**json.loads(original), "step": 3}))
            with self.assertRaisesRegex(ValueError, "epoch or step"):
                load_checkpoint(latest, "cpu")
            latest.write_bytes(original)
            publish(root, "latest", load(direct/"epoch-0002.json"), export_state)
            self.assertFalse(prior_generation.exists())
            self.assertEqual(load_checkpoint(latest, "cpu")["step"], 4)
            for option, value, message in (("--epochs","3","Cosine resume"),("--seed","1","Resume options"),
                                           ("--archive-split-seed","2","Resume options")):
                run(replay,"--resume",str(first),option,value,fail=message)
            for key in ("layout","optimizer_names","slots","marker","map","limit"):
                bad = load(first)
                if key=="layout":
                    bad["config"]["t50416_layout"]["scale"]=255
                elif key=="optimizer_names":
                    bad["config"][key][0].reverse()
                elif key=="slots":
                    bad["optimizer"]["param_groups"][0]["params"].reverse()
                elif key=="limit":
                    bad["model"]["t50416_weights"][1,0] = 1
                elif key=="map":
                    bad["model"]["king_map"][0]+=1
                else:
                    bad["model"]["t50416_marker"][1]^=1
                torch.save(bad, root/"bad.pt")
                run(replay,"--resume",str(root/"bad.pt"),fail="ValueError")
            original_archive = a.read_bytes()
            stat = a.stat()
            changed = rows[:48].copy()
            changed["score"][0] += 1
            changed.tofile(a)
            os.utime(a, ns=(stat.st_atime_ns, stat.st_mtime_ns))
            run(replay, "--resume", str(first), fail="input_sha256")
            a.write_bytes(original_archive)
            os.utime(a, ns=(stat.st_atime_ns, stat.st_mtime_ns))
            converter.write_text(converter.read_text()+"\n")
            run(replay,"--resume",str(first),fail="input_sha256")
            with open(resolve(first).parent/"net.nnue","ab") as net:
                net.write(b"x")
            with self.assertRaisesRegex(ValueError,"hash mismatch"):
                resolve(first)
