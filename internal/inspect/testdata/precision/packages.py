# SYNTHETIC FIXTURE — invented org token only (NO client repo content).
# SPIKE-3 §4 noise CLASS 1: language/SDK package short-names dominate the STRIP
# queue (import/package is the single largest candidate type on every code repo;
# 98% noise on code-poly stacks). Each `import X` below surfaces X as a bare
# CategoryTerm review candidate. The package roots are PUBLIC ecosystem names
# (PyPI / stdlib short-names that live in the Wave-1 packageNoiseRoots gazetteer);
# the single planted SYNTHETIC org token is "orgcorp".
#
# expected-noise (gazetteer should auto-KEEP/drop these):
#   nltk tqdm boto3 shutil glob pprint numpy pandas scipy sklearn fastapi
#   pydantic sqlalchemy celery pytest httpx aiohttp click rich
# expected-signal (must STILL surface in top-N in both runs): orgcorp

import nltk
import tqdm
import boto3
import shutil
import glob
import pprint
import numpy
import pandas
import scipy
import sklearn
import fastapi
import pydantic
import sqlalchemy
import celery
import pytest
import httpx
import aiohttp
import click
import rich

# The single planted SYNTHETIC org token: an internal first-party package that
# is NOT in any ecosystem gazetteer and MUST keep surfacing for review.
import orgcorp_billing
from orgcorp_platform import ledger
from orgcorp_platform import settlement
