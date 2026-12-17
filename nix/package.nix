{
  lib,
  buildGoModule,
  go_1_27,
  fetchurl,
  stdenv,
  nodejs,
  yarnConfigHook,
  fetchYarnDeps,
  zip,
  gitRev ? "unknown",
  version ? "4.23.25",
}:

let
  # Pin Go >= 1.27.5 until locked nixpkgs bumps past go1.27.4 (fixes stdlib
  # advisories GO-2026-7037..7052 flagged by govulncheck).
  go1275 =
    if lib.versionAtLeast go_1_27.version "1.27.5" then
      go_1_27
    else
      go_1_27.overrideAttrs (_: rec {
        version = "1.27.5";
        src = fetchurl {
          url = "https://go.dev/dl/go${version}.src.tar.gz";
          hash = "sha256-cri6xmlmaxpycG8HA7q/iTbzFhg6/UzcR5rbKlmzR3k=";
        };
      });

  buildGoModuleFixed = buildGoModule.override { go = go1275; };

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
      hash = "sha256-avSW8Mx4KiYOXcvbNFqIkelHx9APJhbgAOdrjqnIqZ8=";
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
buildGoModuleFixed {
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

  vendorHash = "sha256-rMOxW/LkNEng3AkWhiP+ql/u1b2IEOJjlIj6w90bZV8=";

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

  postInstall = ''
    if [ -e "$out/bin/Cloudreve" ] && [ ! -e "$out/bin/cloudreve" ]; then
      mv "$out/bin/Cloudreve" "$out/bin/cloudreve"
    fi
  '';

  passthru = {
    inherit frontend;
    go = go1275;
  };

  meta = {
    description = "Self-hosted file management and sharing system (hardened NAS build)";
    homepage = "https://github.com/cloudreve/Cloudreve";
    license = lib.licenses.gpl3Plus;
    mainProgram = "cloudreve";
    platforms = lib.platforms.linux;
  };
}
