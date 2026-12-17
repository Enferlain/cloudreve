{
  lib,
  buildGoModule,
  stdenv,
  nodejs,
  yarnConfigHook,
  fetchYarnDeps,
  zip,
  gitRev ? "unknown",
  version ? "4.23.25",
}:

let
  frontend = stdenv.mkDerivation {
    pname = "cloudreve-frontend";
    inherit version;

    src = lib.cleanSourceWith {
      src = ../frontend;
      filter = path: type:
        let
          base = baseNameOf path;
        in
        !(type == "directory" && (base == "node_modules" || base == "build" || base == ".vite"));
    };

    offlineCache = fetchYarnDeps {
      yarnLock = ../frontend/yarn.lock;
      # Placeholder until pinned against the nixpkgs revision in flake.lock.
      hash = lib.fakeHash;
    };

    nativeBuildInputs = [
      nodejs
      yarnConfigHook
      zip
    ];

    buildPhase = ''
      runHook preBuild

      export NODE_OPTIONS="--max-old-space-size=4096"
      yarn --offline build

      mkdir -p assets "$out/share/cloudreve"
      cp -r build assets/build
      zip -r "$out/share/cloudreve/assets.zip" assets/build

      runHook postBuild
    '';

    installPhase = ''
      runHook preInstall
      test -s "$out/share/cloudreve/assets.zip"
      runHook postInstall
    '';
  };
in
buildGoModule {
  pname = "cloudreve";
  inherit version;

  src = lib.cleanSourceWith {
    src = ../.;
    filter = path: type:
      let
        rel = lib.removePrefix (toString ../. + "/") (toString path);
        base = baseNameOf path;
      in
      !(
        base == ".git"
        || base == "result"
        || rel == "AUDIT_REPORT.md"
        || rel == "PLAN.md"
        || rel == "frontend"
        || lib.hasPrefix "frontend/" rel
        || rel == "desktop"
        || lib.hasPrefix "desktop/" rel
        || rel == "android"
        || lib.hasPrefix "android/" rel
        || rel == "docs"
        || lib.hasPrefix "docs/" rel
        || rel == "application/statics/assets.zip"
      );
  };

  # Placeholder until pinned against go.mod / go.sum with nix build.
  vendorHash = lib.fakeHash;

  env.CGO_ENABLED = 0;

  subPackages = [ "." ];

  ldflags = [
    "-s"
    "-w"
    "-X github.com/cloudreve/Cloudreve/v4/application/constants.BackendVersion=${version}"
    "-X github.com/cloudreve/Cloudreve/v4/application/constants.LastCommit=${gitRev}"
    "-X github.com/cloudreve/Cloudreve/v4/application/constants.DisableSelfUpdate=true"
  ];

  preBuild = ''
    install -Dm644 ${frontend}/share/cloudreve/assets.zip application/statics/assets.zip
  '';

  preCheck = ''
    install -Dm644 ${frontend}/share/cloudreve/assets.zip application/statics/assets.zip
  '';

  passthru = {
    inherit frontend;
  };

  meta = {
    description = "Self-hosted file management and sharing system (hardened NAS build)";
    homepage = "https://github.com/cloudreve/Cloudreve";
    license = lib.licenses.gpl3Plus;
    mainProgram = "cloudreve";
    platforms = lib.platforms.linux;
  };
}
