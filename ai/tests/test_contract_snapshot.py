import shutil

import pytest

from faq_ai import contracts


def test_pinned_consumer_snapshot_matches_backend_author_version():
    manifest = contracts.verify_contracts()
    assert manifest["commit"] == "6139d558118ff9b29126ce5217e341891daa6665"
    assert contracts.sha256_lf(contracts.PROTO) == "11947140ff1d1dd537303a2f33768ad8253bc029504b182c05d6101582a90c04"
    assert contracts.CONTRACTS.is_relative_to(contracts.AI_ROOT)


def test_edited_contract_is_rejected_without_touching_shared_files(tmp_path, monkeypatch):
    target = tmp_path / "contracts"
    shutil.copytree(contracts.CONTRACTS, target)
    target.joinpath("fixtures.json").write_text("{}", encoding="utf-8")
    monkeypatch.setattr(contracts, "CONTRACTS", target)
    with pytest.raises(ValueError, match="snapshot changed"):
        contracts.verify_contracts()
