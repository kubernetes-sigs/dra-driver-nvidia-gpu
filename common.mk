# Copyright The Kubernetes Authors
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#    https://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

VENDOR := nvidia.com

API_BASE := api/$(VENDOR)
PKG_BASE := pkg/$(VENDOR)

CLIENT_APIS := resource/v1beta1
CLIENT_SOURCES += $(patsubst %, $(API_BASE)/%, $(CLIENT_APIS))

DEEPCOPY_SOURCES = $(CLIENT_SOURCES) $(API_BASE)/resource/config/v1alpha1

PLURAL_EXCEPTIONS = ""
