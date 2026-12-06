from pathlib import Path

import yaml


def test_image_workflow_builds_and_publishes_except_on_pull_requests():
    workflow = yaml.load(
        Path(".github/workflows/image.yml").read_text(), Loader=yaml.BaseLoader
    )
    assert "pull_request" in workflow["on"]
    assert "main" in workflow["on"]["push"]["branches"]
    assert "v*" in workflow["on"]["push"]["tags"]
    assert workflow["permissions"]["packages"] == "write"
    steps = workflow["jobs"]["image"]["steps"]
    build = next(step for step in steps if step.get("uses", "").startswith("docker/build-push-action@"))
    assert build["with"]["push"] == "${{ github.event_name != 'pull_request' }}"
    assert build["with"]["tags"] == "${{ steps.meta.outputs.tags }}"
    assert any(step.get("uses", "").startswith("docker/login-action@") for step in steps)


def test_published_image_includes_optional_oauth_dependencies():
    workflow = yaml.load(
        Path(".github/workflows/image.yml").read_text(), Loader=yaml.BaseLoader
    )
    steps = workflow["jobs"]["image"]["steps"]
    build = next(step for step in steps if step.get("uses", "").startswith("docker/build-push-action@"))
    assert "INSTALL_OAUTH=true" in build["with"].get("build-args", "")
