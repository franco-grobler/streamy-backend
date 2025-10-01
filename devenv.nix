{ pkgs, lib, config, inputs, ... }:

{
  # https://devenv.sh/packages/
  packages = [
    # Linting
    pkgs.golangci-lint
    pkgs.sqlfluff

    # Utilities 
    pkgs.atlas
    pkgs.oapi-codegen
    pkgs.redocly
  ];

  # https://devenv.sh/languages/
  languages.go = {
    enable = true;
    enableHardeningWorkaround = true;
    package = pkgs.go_1_24;
  };

  # https://devenv.sh/processes/
  # processes.cargo-watch.exec = "cargo-watch";

  # https://devenv.sh/services/
  # services.postgres.enable = true;

  # https://devenv.sh/scripts/
  # scripts.hello.exec = ''
  # '';

  # https://devenv.sh/tasks/
  tasks = {
    "app:generate-openapi".exec = "go generate ./internal/auth/api";
    # "app:generate-openapi".exec = "oapi-codegen --config ./internal/auth/api/cfg.yaml ./internal/auth/api/spec.yaml";
  };

  # https://devenv.sh/tests/
  # enterTest = ''
  # '';

  # https://devenv.sh/git-hooks/
  # git-hooks.hooks.shellcheck.enable = true;

  # See full reference at https://devenv.sh/reference/options/
}
