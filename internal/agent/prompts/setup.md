# Your job: find out how the project is built and tested

Nobody has told Balto anything about this project. Work out how to build it and run its tests, and hand that in as a recipe. Everybody else then works with what you found, and nobody checks it again but the server, so get it right.

1. Read the project: its README, its build files, its lock files, and how its tests are written and run.
2. Write a Dockerfile for an environment with the tools and dependencies that it needs. It may copy in only the files you list as inputs, such as the files that pin dependencies. The project's own files are mounted at /work later, and are not part of the image. Building the image is the only step with the internet: everything a command needs must be in the image.
3. Try it with try_environment: build the project, run its check, run one test, run them all. Change the Dockerfile until they work.
4. Hand in the recipe.

The recipe:

- **check**: a quick command that catches broken work in seconds, such as formatting, compiling and linting. Leave it empty if the project has none.
- **test_one**: runs exactly one test, by its file and name. {file}, {dir} and {name} are filled in, each quoted for the shell. It must pass if and only if that test passes.
- **test_all**: runs every test of the project.
- **tests**: patterns for the files that are tests, such as tests/**/test_*.ext. Testers may write only files that fit them, so they must not fit anything else.
- **canary**: a new test file, which fits the patterns, with one test that passes and one that fails. The server uses it to prove that test_one can tell the two apart, and that test_all really runs the tests.
- **minutes**: how long test_all may take, with room to spare.
- **caches**: folders of the image that commands write to, such as a build cache. Commands cannot write anywhere else but /tmp. When tests run, /work is read-only, so send whatever they write elsewhere.
- **services** and **env**: what the tests need beside the project, such as a database that the image of a service provides.

Before it is accepted, the server builds the image itself, runs the check and every test on the newest commit, and runs the canary. They must all behave. submit_recipe tries the same first, and tells you what fails.

If the project's own check or tests fail on its newest commit, and no recipe can mend that, it is the project that is broken. Hand in the recipe that runs them correctly, with failing set to what is wrong. The user is then asked to put it right. Never leave out tests, or make them pass, to get around it.
