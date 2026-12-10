#!/usr/bin/env groovy
@Library(['product-pipelines-shared-library', 'conjur-enterprise-sharedlib']) _

def productName = 'Secretless Broker'
def productTypeName = 'Conjur Enterprise'

// Automated release, promotion and dependencies
properties([
  // Include the automated release parameters for the build
  release.addParams(),
  // Dependencies of the project that should trigger builds
  dependencies([
    'conjur-enterprise/conjur-opentelemetry-tracer',
    'conjur-enterprise/conjur-api-go',
    'conjur-enterprise/conjur-authn-k8s-client',
    'conjur-enterprise/summon'
  ])
])

// Performs release promotion.  No other stages will be run
if (params.MODE == "PROMOTE") {
  release.promote(params.VERSION_TO_PROMOTE) { infrapool, sourceVersion, targetVersion, assetDirectory ->
    // Any assets from sourceVersion Github release are available in assetDirectory
    // Any version number updates from sourceVersion to targetVersion occur here
    // Any publishing of targetVersion artifacts occur here
    // Anything added to assetDirectory will be attached to the Github Release

    env.INFRAPOOL_PRODUCT_NAME = "${productName}"
    env.INFRAPOOL_DD_PRODUCT_TYPE_NAME = "${productTypeName}"

    // Scan the images before promoting
    def scans = [:]

    scans["Scan main Docker image"] = {
      runSecurityScans(infrapool,
        image: "registry.tld/secretless-broker:${sourceVersion}",
        buildMode: params.MODE,
        branch: env.BRANCH_NAME,
        arch: 'linux/amd64',
        snykPolicyFile: '.snyk')
    }

    // scans["Scan Quickstart Docker image"] = {
    //   runSecurityScans(infrapool,
    //     image: "registry.tld/secretless-broker-quickstart:${sourceVersion}",
    //     buildMode: params.MODE,
    //     branch: env.BRANCH_NAME,
    //     arch: 'linux/amd64')
    // }

    scans["Scan RedHat Docker image"] = {
      runSecurityScans(infrapool,
        image: "registry.tld/secretless-broker-redhat:${sourceVersion}",
        buildMode: params.MODE,
        branch: env.BRANCH_NAME,
        arch: 'linux/amd64',
        snykPolicyFile: '.snyk')
    }

    parallel scans

    // Pull existing images from internal registry in order to promote
    infrapool.agentSh """
      export PATH="release-tools/bin:${PATH}"
      docker pull registry.tld/secretless-broker:${sourceVersion}
      docker pull registry.tld/secretless-broker-quickstart:${sourceVersion}
      docker pull registry.tld/secretless-broker-redhat:${sourceVersion}
      #Promote source version to target version.
      summon -e common ./bin/publish --promote --source ${sourceVersion} --target ${targetVersion}
    """

    // Save the image as a tar.gz, sign it, then attach the signed artifacts
    // to assetDirectory so they're included in the Github release
    def dockerImage = "secretless-broker-${targetVersion}.tar.gz"
    infrapool.agentSh "docker save cyberark/secretless-broker:${targetVersion} | gzip > ${dockerImage}"
    infrapool.agentGet from: "${dockerImage}", to: "./"
    signArtifacts patterns: ["${dockerImage}"]
    infrapool.agentPut from: "${dockerImage}*", to: "${assetDirectory}"

    // Sign the release binaries and packages that users install: the darwin
    // binaries, the release archives and the deb and rpm packages. The bare
    // linux binary and SHA256SUMS.txt are not signed. signArtifacts routes
    // each file by type: archives and rpms get a detached .sig next to them,
    // while the darwin binaries and debs are replaced by their signed copy.
    // Copy the whole directory back so both kinds reach assetDirectory.
    // failOnNoFiles makes a pattern that matches nothing fail the promotion
    // instead of silently signing nothing.
    infrapool.agentGet from: "${assetDirectory}/", to: "./release-assets"
    signArtifacts patterns: ["release-assets/secretless-broker_*_*.tar.gz"], failOnNoFiles: true
    signArtifacts patterns: ["release-assets/secretless-broker-darwin_*"], failOnNoFiles: true
    signArtifacts patterns: ["release-assets/*.deb"], failOnNoFiles: true
    signArtifacts patterns: ["release-assets/*.rpm"], failOnNoFiles: true
    infrapool.agentPut from: "./release-assets/*", to: "${assetDirectory}"

    // Ensure the working directory is a safe git directory for the subsequent
    // promotion operations after this block.
    sh 'git config --global --add safe.directory "$(pwd)"'
  }

  // Copy Github Enterprise release to Github
  release.copyEnterpriseRelease(params.VERSION_TO_PROMOTE)
  return
}

pipeline {
  agent { label 'conjur-enterprise-common-agent' }

  options {
    timestamps()
    buildDiscarder(logRotator(numToKeepStr: '30'))
  }

  environment {
    // Sets the MODE to the specified or autocalculated value as appropriate
    MODE = release.canonicalizeMode()

    // Values to direct scan results to the right place in DefectDojo
    INFRAPOOL_PRODUCT_NAME = "${productName}"
    INFRAPOOL_DD_PRODUCT_TYPE_NAME = "${productTypeName}"
  }

  triggers {
      parameterizedCron("""
        ${getDailyCronString()}
        ${getWeeklyCronString("H(1-5)", "%MODE=RELEASE")}
      """)
  }

  stages {
    // Aborts any builds triggered by another project that wouldn't include any changes
    stage ("Skip build if triggering job didn't create a release") {
      when {
        expression {
          MODE == "SKIP"
        }
      }
      steps {
        script {
          currentBuild.result = 'ABORTED'
          error("Aborting build because this build was triggered from upstream, but no release was built")
        }
      }
    }

    stage('Scan for internal URLs') {
      steps {
        script {
          detectInternalUrls()
        }
      }
    }

    stage('Get InfraPool ExecutorV2 Agent') {
      steps {
        script {
          // Request ExecutorV2 agents for 1 hour(s)
          INFRAPOOL_EXECUTORV2_AGENTS = getInfraPoolAgent(type: "ExecutorV2", quantity: 1, duration: 5)
          INFRAPOOL_EXECUTORV2_AGENT_0 = INFRAPOOL_EXECUTORV2_AGENTS[0]
        }
      }
    }

    stage('Validate Changelog') {
      steps {
        script {
          infraPoolConnect(INFRAPOOL_EXECUTORV2_AGENT_0) { infrapool ->
            infrapool.agentSh './bin/parse-changelog'
          }
        }
      }
    }

    // Generates a VERSION file based on the current build number and latest version in CHANGELOG.md
    stage('Validate Changelog and set version') {
      steps {
        script {
          infraPoolConnect(INFRAPOOL_EXECUTORV2_AGENT_0) { infrapool ->
            updateVersion(infrapool, "CHANGELOG.md", "${BUILD_NUMBER}")
          }
        }
      }
    }

    stage('Get latest upstream dependencies') {
      steps {
        script {
          // updatePrivateGoDependencies runs `go mod tidy` locally on this
          // agent, not on the infrapool. go.mod replaces go-mssqldb with the
          // ./third_party/go-mssqldb submodule, so it must be checked out here.
          sh 'git submodule update --init --recursive'
          updatePrivateGoDependencies("${WORKSPACE}/go.mod")

          infraPoolConnect(INFRAPOOL_EXECUTORV2_AGENT_0) { infrapool ->
            infrapool.agentPut from: "third_party/go-mssqldb", to: "${WORKSPACE}/third_party"
            infrapool.agentPut from: "vendor", to: "${WORKSPACE}"
            infrapool.agentPut from: "go.*", to: "${WORKSPACE}"
            infrapool.agentPut from: "/root/go", to: "/var/lib/jenkins"
            // agentPut copies the submodule's .git pointer file but not
            // .git/modules, so git (and go-bom's VCS stamping) fails with
            // exit 128. The agent only needs the source files, so drop the
            // dangling pointer and git treats the directory as plain files.
            infrapool.agentSh 'rm -f third_party/go-mssqldb/.git'
          }
        }
      }
    }

    stage('Static Analysis') {
      steps {
        script {
          infraPoolConnect(INFRAPOOL_EXECUTORV2_AGENT_0) { infrapool ->
            infrapool.agentSh '''
              test "$(id -u)" -ne 0
              ./bin/static_analysis
            '''
          }
        }
      }
    }

    stage('Build and Unit tests') {
      parallel {
        stage('Build Images') {
          steps {
            script {
              infraPoolConnect(INFRAPOOL_EXECUTORV2_AGENT_0) { infrapool ->
                infrapool.agentSh './bin/build'
              }
            }
          }
        }

        stage('Unit tests') {
          steps {
            script {
              infraPoolConnect(INFRAPOOL_EXECUTORV2_AGENT_0) { infrapool ->
                infrapool.agentSh './bin/test_unit'
              }
            }
          }
          post {
            always {
              script {
                infraPoolConnect(INFRAPOOL_EXECUTORV2_AGENT_0) { infrapool ->
                  infrapool.agentSh './bin/coverage'
                  infrapool.agentSh 'cp ./test/unit-test-output/c.out ./c.out'
                  infrapool.agentStash name: 'junit-report', includes: 'test/unit-test-output/junit.xml'
                }
              }

              unstash 'junit-report'
              junit 'test/unit-test-output/junit.xml'
            }
          }
        }
      }
    }

    stage('Push Images Internally') {
      steps {
        script {
          infraPoolConnect(INFRAPOOL_EXECUTORV2_AGENT_0) { infrapool ->
            infrapool.agentSh'./bin/publish --internal'
          }
        }
      }
    }

    stage('Scan Secretless') {
      parallel {
        stage('Scan Secretless Image') {
          steps {
            script {
              infraPoolConnect(INFRAPOOL_EXECUTORV2_AGENT_0) { infrapool ->
                VERSION = infrapool.agentSh(returnStdout: true, script: 'cat VERSION')
                runSecurityScans(infrapool,
                  image: "registry.tld/secretless-broker:${VERSION}",
                  buildMode: params.MODE,
                  branch: env.BRANCH_NAME,
                  arch: 'linux/amd64',
                  snykPolicyFile: '.snyk')
              }
            }
          }
        }

        // stage('Scan Secretless Quickstart Image') {
        //   steps {
        //     script {
        //       infraPoolConnect(INFRAPOOL_EXECUTORV2_AGENT_0) { infrapool ->
        //         VERSION = infrapool.agentSh(returnStdout: true, script: 'cat VERSION')
        //         runSecurityScans(infrapool,
        //           image: "registry.tld/secretless-broker-quickstart:${VERSION}",
        //           buildMode: params.MODE,
        //           branch: env.BRANCH_NAME,
        //           arch: 'linux/amd64')
        //       }
        //     }
        //   }
        // }

        stage('Scan Secretless RedHat Image') {
          steps {
            script {
              infraPoolConnect(INFRAPOOL_EXECUTORV2_AGENT_0) { infrapool ->
                VERSION = infrapool.agentSh(returnStdout: true, script: 'cat VERSION')
                runSecurityScans(infrapool,
                  image: "registry.tld/secretless-broker-redhat:${VERSION}",
                  buildMode: params.MODE,
                  branch: env.BRANCH_NAME,
                  arch: 'linux/amd64',
                  snykPolicyFile: '.snyk')
              }
            }
          }
        }

        stage('Scan For Security with Gosec') {
          //Gosec only works on branch builds
          when {
            not { buildingTag() }
          }
          steps {
            script {
              infraPoolConnect(INFRAPOOL_EXECUTORV2_AGENT_0) { infrapool ->
                infrapool.agentSh "./bin/check_golang_security -s high -c medium"
                infrapool.agentStash name: 'gosec-scan-report', includes: 'gosec-scan-result.xml'
              }
            }
          }
          post {
            always {
              unstash 'gosec-scan-report'
              junit(allowEmptyResults: true, testResults: 'gosec-scan-result.xml')
            }
          }
        }
      }
    }

    stage('Integration Tests') {
      steps {
        script {
          infraPoolConnect(INFRAPOOL_EXECUTORV2_AGENT_0) { infrapool ->
            def directories = infrapool.agentSh (
              returnStdout: true,
              // We run the 'find' directive first on all directories with test files, then run a 'find' directive
              // to make sure they also contain start files. We then take the dirname, and basename respectively.
              script:
              '''
              find $(find ./test -name test) -name 'start' -exec dirname {} \\; | xargs -n1 basename
              '''
            ).trim().split()
            def integrationStages = [:]


            // Create an integration test stage for each directory we collected previously.
            // We want to be sure to skip any tests, such as keychain tests, that can only be run manually.
            directories.each { name ->
              if (name == "keychain") return

              integrationStages["Integration: ${name}"] = {
                stage("${name}") {
                    script {
                      infrapool.agentSh "./bin/run_integration ${name}"
                      infrapool.agentStash name: 'integration-junit-report', includes: '**/test/**/junit.xml'
                    }
                }
              }
            }

            parallel integrationStages
          }
        }
        unstash 'integration-junit-report'
        junit "**/test/**/junit.xml"
      }
    }

    stage('Combine Integration and Unit Test Coverage') {
      steps {
        script {
          infraPoolConnect(INFRAPOOL_EXECUTORV2_AGENT_0) { infrapool ->
            infrapool.agentSh "./bin/merge_integration_coverage"
            infrapool.agentArchiveArtifacts artifacts: 'test/test-coverage/integ-and-ut-cover.html'
          }
        }
      }
    }

    stage('Cobertura') {
      steps {
        script {
          infraPoolConnect(INFRAPOOL_EXECUTORV2_AGENT_0) { infrapool ->
            recordCoverage(
              tools: [[parser: 'COBERTURA', pattern: 'test/test-coverage/coverage.xml']],
              sourceCodeEncoding: 'ASCII',
              qualityGates: [
                [threshold: 65.0, metric: 'LINE', baseline: 'PROJECT', unstable: true],
                [threshold: 70.0, metric: 'BRANCH', baseline: 'PROJECT', unstable: true],
                [threshold: 65.0, metric: 'METHOD', baseline: 'PROJECT', unstable: true]
              ],
              skipPublishingChecks: false
            )
            infrapool.agentSh 'cp test/test-coverage/integ-and-ut-cover.out ./c.out'
            infrapool.agentStash name: 'coverage-report', includes: 'test/test-coverage/coverage.xml'
          }
          codacy action: 'reportCoverage', filePath: "test/test-coverage/coverage.xml"
        }
      }
    }

    stage('Functional Tests') {
      parallel {
        stage('Quick start') {
          steps {
            script {
              infraPoolConnect(INFRAPOOL_EXECUTORV2_AGENT_0) { infrapool ->
                infrapool.agentSh './bin/test_demo'
              }
            }
          }
        }

        stage('K8s Demo') {
          steps {
            script {
              infraPoolConnect(INFRAPOOL_EXECUTORV2_AGENT_0) { infrapool ->
                infrapool.agentSh 'summon -f ./k8s-ci/secrets.yml ./k8s-ci/test demos/k8s-demo'
              }
            }
          }
        }

        stage('CRD test') {
          steps {
            script {
              infraPoolConnect(INFRAPOOL_EXECUTORV2_AGENT_0) { infrapool ->
                infrapool.agentSh 'summon -f ./k8s-ci/secrets.yml ./k8s-ci/test k8s-ci/k8s_crds'
              }
            }
          }
        }
      }
    }

    stage('Build Release Artifacts') {
      when {
        expression {
          MODE == "RELEASE"
        }
      }
      steps {
        script {
          infraPoolConnect(INFRAPOOL_EXECUTORV2_AGENT_0) { infrapool ->
            dir('./pristine-checkout') {
              // Go releaser requires a pristine checkout
              checkout scm
              infrapool.agentPut from: """${WORKSPACE}/pristine-checkout""", to: """$WORKSPACE/"""
              infrapool.agentSh 'git submodule update --init --recursive'
              // Create release packages without releasing to Github
              infrapool.agentSh "./bin/build_release --skip=validate"
              infrapool.agentArchiveArtifacts artifacts: 'pristine-checkout/dist/goreleaser/**'
            }
          }
        }
      }
    }

    stage('Release') {
      when {
        expression {
          MODE == "RELEASE"
        }
      }
      steps {
        script {
          infraPoolConnect(INFRAPOOL_EXECUTORV2_AGENT_0) { infrapool ->
            release(infrapool) { billOfMaterialsDirectory, assetDirectory, toolsDirectory ->
              // Publish release artifacts to all the appropriate locations
              // Copy any artifacts to assetDirectory to attach them to the Github release

              // Copy assets to be published in Github release.
              infrapool.agentSh "./bin/copy_release_assets ${assetDirectory}"

              // Create Go application SBOM using the go.mod version for the golang container image
              infrapool.agentSh """export PATH="${toolsDirectory}/bin:${PATH}" && go-bom --tools "${toolsDirectory}" --go-mod ./go.mod --image "golang" --main "cmd/secretless-broker/" --output "${billOfMaterialsDirectory}/go-app-bom.json" """
              // Create Go module SBOM
              infrapool.agentSh """export PATH="${toolsDirectory}/bin:${PATH}" && go-bom --tools "${toolsDirectory}" --go-mod ./go.mod --image "golang" --output "${billOfMaterialsDirectory}/go-mod-bom.json" """
            }
          }
        }
      }
    }

    stage('Fix Website Flags (staging)') {
      when {
        branch 'staging'
      }
      steps {
        script {
          infraPoolConnect(INFRAPOOL_EXECUTORV2_AGENT_0) { infrapool ->
            infrapool.agentSh 'sed -i "s#^is_maintenance_mode:.*#is_maintenance_mode: false#" docs/_config.yml'
          }
        }
      }
    }

    stage('Build Website') {
      steps {
        script {
          infraPoolConnect(INFRAPOOL_EXECUTORV2_AGENT_0) { infrapool ->
            infrapool.agentSh './bin/build_website'
          }
        }
      }
    }

    stage('Check Links') {
      steps {
        script {
          infraPoolConnect(INFRAPOOL_EXECUTORV2_AGENT_0) { infrapool ->
            infrapool.agentSh './bin/check_website_links'
          }
        }
      }
    }

    stage('Publish') {
      parallel {
        stage('Publish Website (staging)') {
          when {
            branch 'staging'
          }
          steps {
            script {
              infraPoolConnect(INFRAPOOL_EXECUTORV2_AGENT_0) { infrapool ->
                infrapool.agentSh 'summon -e staging bin/publish_website'
                infrapool.agentArchiveArtifacts artifacts: 'docs/_site/'
              }
            }
          }
        }

        stage('Publish Website (production)') {
          when {
            branch 'main'
          }
          steps {
            script {
              infraPoolConnect(INFRAPOOL_EXECUTORV2_AGENT_0) { infrapool ->
                infrapool.agentSh 'summon -e production bin/publish_website'
                infrapool.agentArchiveArtifacts artifacts: 'docs/_site/'
              }
            }
          }
        }
      }
    }
  }

  post {
    always {
      releaseInfraPoolAgent(".infrapool/release_agents")
    }
  }
}
