from cl_fetch_codes import code_infos


def test_code_infos_follows_pagination_keys():
    pages = {"": {"code_infos": [{"code_id": "1"}], "pagination": {"next_key": "AAE="}},
             "AAE%3D": {"code_infos": [{"code_id": "2"}], "pagination": {"next_key": None}}}
    fetch = lambda url: pages[url.rsplit("pagination.key=", 1)[1]]
    assert [info["code_id"] for info in code_infos("http://lcd", fetch)] == ["1", "2"]
